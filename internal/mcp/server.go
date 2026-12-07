// Package mcp serves the tool registry over the Model Context Protocol on a byte stream (stdio):
// newline-delimited JSON-RPC 2.0 messages, one per line, as the protocol's stdio transport
// defines. It implements the subset a tool server needs: initialize, ping, tools/list,
// tools/call with progress notifications, and cancellation.
//
// Every connection is one agent: its calls carry one lease owner id and one connection handle, so
// the session manager gives it its own default session and ends its leases when the connection
// closes.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Protocol versions this server speaks, newest first.
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	// codeNotInitialized answers requests other than initialize and ping before initialize.
	codeNotInitialized = -32002
)

// DefaultEOFGrace is how long calls still running when the client closes its input may finish
// and answer before they are cancelled.
const DefaultEOFGrace = 30 * time.Second

// maxMessage bounds one incoming message.
const maxMessage = 16 << 20

// Options configure a Server.
type Options struct {
	// Registry is the bound tool registry.
	Registry *tools.Registry
	// Render renders a tool result as the text the model reads. It must mask secrets. Nil means
	// tools.Render in text mode.
	Render func(*tools.Result) string
	// RenderJSON renders the JSON envelope for structured content (only with Structured).
	RenderJSON func(*tools.Result) string
	// Mask hides secret values in progress messages. Nil leaves them as they are.
	Mask func(string) string
	// WithCaller attaches the caller to a call's context. Nil leaves the context as it is.
	WithCaller func(ctx context.Context, c session.Caller) context.Context
	// OnInitialize runs once per connection, when the client first initializes, before the
	// answer is sent: the caller's owner id is fixed from then on.
	OnInitialize func(ctx context.Context, c session.Caller)
	// EOFGrace is how long running calls may finish after the client closes its input (zero
	// means DefaultEOFGrace; negative cancels them at once).
	EOFGrace time.Duration
	// OnDisconnect runs when a connection ends, after its calls returned and before its
	// connection handle is closed (which ends its remaining leases): the place to close the
	// sessions the caller owns.
	OnDisconnect func(ctx context.Context, c session.Caller)
	// Name and Version are reported in serverInfo.
	Name, Version string
	// Instructions are sent in the initialize result.
	Instructions string
	// Tools is "all" (or empty) or a comma-separated list of the tools to expose.
	Tools string
	// Prefix is prepended to every tool name.
	Prefix string
	// Structured adds the JSON envelope as structuredContent.
	Structured bool
	// Forward, when set, sends every call that passes the tool filter to another process (the
	// background service) instead of running it on Registry, which then only describes the
	// tools. A forwarded result is rendered with the text the far side made of it.
	Forward Forwarder
	// Logger receives diagnostics; it must not write to the protocol stream.
	Logger *slog.Logger
}

// Server serves MCP connections.
type Server struct {
	o     Options
	calls *Dispatcher
	conns atomic.Uint64
}

// New returns a server. It fails if the tool filter names an unknown tool.
func New(o Options) (*Server, error) {
	if o.Registry == nil {
		return nil, errors.New("mcp: no registry")
	}
	if o.Render == nil {
		o.Render = func(r *tools.Result) string { return tools.Render(r, tools.ModeText) }
	}
	if o.RenderJSON == nil {
		o.RenderJSON = func(r *tools.Result) string { return tools.Render(r, tools.ModeJSON) }
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return s }
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Name == "" {
		o.Name = "reya-browser"
	}
	calls, err := NewDispatcher(o.Registry, o.Tools, o.Prefix, o.WithCaller)
	if err != nil {
		return nil, err
	}
	return &Server{o: o, calls: calls}, nil
}

// CheckTools checks a tool filter ("all", empty, or a comma-separated list of names) and a name
// prefix against a registry: every name must be a listed tool, and the prefix plus each tool
// name must be a name MCP clients take ([a-zA-Z0-9_-]{1,64}). It returns the enabled set (nil
// means all). The command line calls it before the engine starts.
func CheckTools(reg *tools.Registry, list, prefix string) (map[string]bool, error) {
	var enabled map[string]bool
	if t := strings.TrimSpace(list); t != "" && t != "all" {
		enabled = map[string]bool{}
		for _, n := range strings.Split(t, ",") {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			sp, ok := reg.Lookup(n)
			if !ok || sp.Name != n || !slices.Contains(reg.Listed(), sp) {
				return nil, fmt.Errorf("mcp: unknown tool %q in the tool list", n)
			}
			if !sp.Servable() {
				return nil, fmt.Errorf("mcp: tool %q is not available yet", n)
			}
			enabled[n] = true
		}
		if len(enabled) == 0 {
			return nil, errors.New(`mcp: the tool list names no tool; give "all" or tool names`)
		}
	}
	for _, sp := range reg.Listed() {
		if enabled != nil && !enabled[sp.Name] {
			continue
		}
		if name := prefix + sp.Name; !validToolName(name) {
			return nil, fmt.Errorf("mcp: tool name %q is not accepted by MCP clients (letters, digits, '_' and '-', at most 64); shorten or change the tool prefix", clipName(name))
		}
	}
	return enabled, nil
}

func validToolName(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func clipName(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

// message is any JSON-RPC message.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// conn is one client connection.
type conn struct {
	s      *Server
	w      io.Writer
	wmu    sync.Mutex
	ref    *session.Conn
	n      uint64
	mu     sync.Mutex
	caller session.Caller
	inited bool
	calls  map[string]*inflight
	wg     sync.WaitGroup
	// callCtx is the parent of every call: cancelled when the server stops, but not when the
	// input ends, so running calls can finish.
	callCtx context.Context
}

type inflight struct {
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

// Serve runs one connection until r ends, ctx is cancelled, or a write fails. In-flight calls
// are cancelled and waited for before it returns.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	c := &conn{s: s, w: w, ref: session.NewConn(), n: s.conns.Add(1), calls: map[string]*inflight{}}
	c.caller = session.Caller{Owner: c.owner("unknown"), Conn: c.ref}
	outer := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	callCtx, cancelCalls := context.WithCancel(outer)
	defer cancelCalls()
	c.callCtx = callCtx

	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			line, err := readLine(br)
			if len(bytes.TrimSpace(line)) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	var err error
loop:
	for {
		select {
		case <-ctx.Done():
			err = ctx.Err()
			break loop
		case e := <-readErr:
			if !errors.Is(e, io.EOF) {
				err = e
			}
			break loop
		case line := <-lines:
			c.handle(ctx, line)
		}
	}
	cancel()
	// The input ended (or the server stops): calls still running may finish and answer within
	// the grace period, so a one-shot client that writes its requests and closes its input still
	// gets its answers. A stopping server cancels them at once.
	grace := s.o.EOFGrace
	if grace == 0 {
		grace = DefaultEOFGrace
	}
	finished := make(chan struct{})
	go func() { c.wg.Wait(); close(finished) }()
	if err != nil || outer.Err() != nil || grace < 0 {
		cancelCalls()
	} else {
		select {
		case <-finished:
		case <-outer.Done():
		case <-time.After(grace):
			s.o.Logger.Warn("calls still running after the input closed were cancelled", "grace", grace)
		}
		cancelCalls()
	}
	<-finished
	if s.o.OnDisconnect != nil {
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		s.o.OnDisconnect(dctx, c.callerNow())
		dcancel()
	}
	c.ref.Close()
	return err
}

// readLine reads one line of at most maxMessage bytes. A longer line is consumed and returned
// truncated, so the parse fails and the client gets an error instead of the server running out of
// memory.
func readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) <= maxMessage {
			buf = append(buf, chunk...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

func (c *conn) owner(client string) string {
	client = strings.Map(func(r rune) rune {
		if r == ':' || r < 0x20 || r == 0x7f {
			return '-'
		}
		return r
	}, client)
	if len(client) > 64 {
		client = client[:64]
	}
	if client == "" {
		client = "unknown"
	}
	return "mcp:" + client + ":" + strconv.Itoa(os.Getpid()) + ":" + strconv.FormatUint(c.n, 10)
}

func (c *conn) callerNow() session.Caller {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caller
}

// send writes one message.
func (c *conn) send(m any) {
	b, err := json.Marshal(m)
	if err != nil {
		c.s.o.Logger.Error("mcp: cannot encode a message", "err", err)
		return
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	b = append(b, '\n')
	if _, err := c.w.Write(b); err != nil {
		c.s.o.Logger.Debug("mcp: write failed", "err", err)
	}
}

func (c *conn) reply(id json.RawMessage, result any) {
	b, err := json.Marshal(result)
	if err != nil {
		c.fail(id, -32603, "result could not be encoded")
		return
	}
	c.send(message{JSONRPC: "2.0", ID: id, Result: b})
}

func (c *conn) fail(id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	c.send(message{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

// handle dispatches one incoming line.
func (c *conn) handle(ctx context.Context, line []byte) {
	var m message
	if t := bytes.TrimSpace(line); len(t) > 0 && t[0] == '[' {
		// JSON-RPC batches are not part of the MCP stdio transport.
		c.fail(nil, codeInvalidRequest, "invalid request: batches are not supported; send one message per line")
		return
	}
	if err := json.Unmarshal(line, &m); err != nil {
		c.fail(nil, codeParse, "parse error")
		return
	}
	isRequest := len(m.ID) > 0 && string(m.ID) != "null"
	if m.Method == "" {
		// A response to a request we never send, or garbage.
		if isRequest && m.Result == nil && m.Error == nil {
			c.fail(m.ID, codeInvalidRequest, "invalid request")
		}
		return
	}
	if m.JSONRPC != "2.0" {
		if isRequest {
			c.fail(m.ID, codeInvalidRequest, `jsonrpc must be "2.0"`)
		}
		return
	}
	if !isRequest {
		c.notification(m)
		return
	}
	c.mu.Lock()
	inited := c.inited
	c.mu.Unlock()
	if !inited && m.Method != "initialize" && m.Method != "ping" {
		c.fail(m.ID, codeNotInitialized, "server not initialized: send initialize first")
		return
	}
	switch m.Method {
	case "initialize":
		c.initialize(ctx, m)
	case "ping":
		c.reply(m.ID, struct{}{})
	case "tools/list":
		c.reply(m.ID, map[string]any{"tools": c.s.toolList()})
	case "tools/call":
		c.call(ctx, m)
	default:
		c.fail(m.ID, codeMethodNotFound, "method not found: "+m.Method)
	}
}

func (c *conn) notification(m message) {
	switch m.Method {
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return
		}
		c.mu.Lock()
		f := c.calls[string(p.RequestID)]
		c.mu.Unlock()
		if f != nil {
			f.cancelled.Store(true)
			f.cancel()
		}
	}
}

func (c *conn) initialize(ctx context.Context, m message) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if len(m.Params) > 0 {
		if err := json.Unmarshal(m.Params, &p); err != nil {
			c.fail(m.ID, codeInvalidParams, "invalid initialize params")
			return
		}
	}
	version := protocolVersions[0]
	if slices.Contains(protocolVersions, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	// The owner id is fixed by the first initialize: one connection is one agent.
	c.mu.Lock()
	first := !c.inited
	if first {
		c.caller.Owner = c.owner(p.ClientInfo.Name)
		c.inited = true
	}
	caller := c.caller
	c.mu.Unlock()
	if first && c.s.o.OnInitialize != nil {
		c.s.o.OnInitialize(ctx, caller)
	}
	res := map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": c.s.o.Name, "version": c.s.o.Version},
	}
	if c.s.o.Instructions != "" {
		res["instructions"] = c.s.o.Instructions
	}
	c.reply(m.ID, res)
}

// toolList is the tools/list result.
func (s *Server) toolList() []tools.MCPTool {
	out := s.calls.Tools()
	for i := range out {
		out[i].Name = s.o.Prefix + out[i].Name
	}
	return out
}

// content is a text content block.
type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// imageContent is an image content block: base64 data and its media type.
type imageContent struct {
	Type     string `json:"type"`
	Data     []byte `json:"data"` // encoded as base64 by encoding/json
	MimeType string `json:"mimeType"`
}

type callResult struct {
	Content           []any           `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

func (c *conn) call(ctx context.Context, m message) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
		c.fail(m.ID, codeInvalidParams, "tools/call needs a tool name")
		return
	}
	cctx, cancel := context.WithCancel(c.callCtx)
	f := &inflight{cancel: cancel}
	key := string(m.ID)
	c.mu.Lock()
	if c.calls[key] != nil {
		c.mu.Unlock()
		cancel()
		c.fail(m.ID, codeInvalidRequest, "a request with this id is still running")
		return
	}
	c.calls[key] = f
	caller := c.caller
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer func() {
			c.mu.Lock()
			delete(c.calls, key)
			c.mu.Unlock()
			cancel()
		}()
		res := c.run(cctx, caller, p.Name, p.Arguments, p.Meta.ProgressToken)
		if f.cancelled.Load() {
			// The client gave up on the call: no response.
			return
		}
		c.reply(m.ID, res)
	}()
}

// run invokes one tool.
func (c *conn) run(ctx context.Context, caller session.Caller, name string, args json.RawMessage, token json.RawMessage) callResult {
	s := c.s
	var r *tools.Result
	var text string
	if s.o.Prefix != "" && !strings.HasPrefix(name, s.o.Prefix) {
		r = tools.ErrorResult(action.New(tools.CodeUnknownTool, fmt.Sprintf("no tool named %q", name),
			"tool names start with "+s.o.Prefix))
	} else {
		var progress func(progress, total float64, message string)
		if len(token) > 0 && string(token) != "null" {
			progress = c.progress(token)
		}
		tool := strings.TrimPrefix(name, s.o.Prefix)
		if s.o.Forward != nil {
			r, text = s.calls.Forward(ctx, caller, tool, args, progress, s.o.Forward)
		} else {
			r = s.calls.Dispatch(ctx, caller, tool, args, progress)
		}
	}
	return s.toolResult(r, text)
}

// toolResult is the tools/call result of r: its text rendering (text when the far side of a
// forwarded call made it, else Render's), the image of a screenshot, and with Structured the
// JSON envelope.
func (s *Server) toolResult(r *tools.Result, text string) callResult {
	if text == "" {
		text = s.o.Render(r)
	}
	out := callResult{Content: []any{content{Type: "text", Text: text}}, IsError: r.IsError()}
	if img := r.Image; img != nil && len(img.Data) > 0 && !r.IsError() {
		// Pixels are not text: the masker cannot read them, so the tool that made the image
		// painted over everything secret before it got here.
		out.Content = append(out.Content, imageContent{Type: "image", Data: img.Data, MimeType: img.MIME})
	}
	if s.o.Structured {
		// The pre-rendered text is already the text content; repeating it in the structured
		// copy would make a client that passes both to the model pay for it twice. The image
		// is its own content block.
		sc := *r
		sc.Text = ""
		sc.Image = nil
		out.StructuredContent = json.RawMessage(s.o.RenderJSON(&sc))
	}
	return out
}

// progress returns a Call.Progress that sends progress notifications for token. Values that do
// not increase are dropped: the protocol requires progress to grow.
func (c *conn) progress(token json.RawMessage) func(progress, total float64, message string) {
	var mu sync.Mutex
	last := -1.0
	return func(progress, total float64, msg string) {
		mu.Lock()
		if progress <= last {
			mu.Unlock()
			return
		}
		last = progress
		mu.Unlock()
		p := map[string]any{"progressToken": token, "progress": progress}
		if total > 0 {
			p["total"] = total
		}
		if msg != "" {
			p["message"] = c.s.o.Mask(msg)
		}
		b, _ := json.Marshal(p)
		c.send(message{JSONRPC: "2.0", Method: "notifications/progress", Params: b})
	}
}
