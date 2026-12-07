// Package mcpfront lets `reya-browser mcp --service` be a thin front for the background service:
// each tool call of an MCP connection is sent to the service's local socket as an agent call, and
// the service's answer is turned into the MCP result the in-process server would give.
//
// One MCP connection is one client of the service (POST /v1/clients), made at the connection's
// first call and kept alive with pings while the connection lives, so the sessions it starts are
// leased to it alone. When the connection ends the client is ended (DELETE /v1/clients/{id}),
// which closes the sessions it still holds, as the in-process server closes them. A front that is
// killed sends nothing: its client expires after the service's idle time, with the same effect.
//
// The front holds no secret and masks nothing: the service masks what it sends (the text, the
// envelope and progress messages). Bodies are never logged.
package mcpfront

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// maxLine bounds one line of the service's answer (a screenshot's base64 rides in the last one).
const maxLine = 64 << 20

// Options configure a Front.
type Options struct {
	// Dial connects to the service's local socket.
	Dial func(ctx context.Context) (net.Conn, error)
	// Token returns the agent token. It is read for every request, so a token file the service
	// writes at its first start is found once it exists. It must never return the operator token.
	Token func() (string, error)
	// Logger receives diagnostics; nil discards them.
	Logger *slog.Logger
	// PingEvery is how often an idle client is kept alive. Zero means a third of the idle time
	// the service names when the client is made.
	PingEvery time.Duration
}

// Front forwards MCP tool calls to the background service.
type Front struct {
	o  Options
	hc *http.Client

	mu    sync.Mutex
	links map[string]*link // by the MCP connection's owner id
}

// link is one MCP connection's client of the service.
type link struct {
	name string
	// mk serialises making the client, so calls that run at once share one.
	mk sync.Mutex

	mu    sync.Mutex
	id    string
	stop  chan struct{} // ends the keep-alive of id
	ended bool
}

// New returns a front.
func New(o Options) *Front {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	// A connection per request: the socket is local and cheap to dial, and a connection kept
	// from before a restart of the service would fail a call the new service never saw.
	tr := &http.Transport{
		DialContext:        func(ctx context.Context, _, _ string) (net.Conn, error) { return o.Dial(ctx) },
		DisableCompression: true,
		DisableKeepAlives:  true,
	}
	return &Front{o: o, hc: &http.Client{Transport: tr}, links: map[string]*link{}}
}

func (f *Front) link(c session.Caller) *link {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.links[c.Owner]
	if l == nil {
		l = &link{name: clientName(c.Owner)}
		f.links[c.Owner] = l
	}
	return l
}

// clientName is the name the service gets for a connection: "mcp-" and the client's name from the
// MCP owner id ("mcp:<client>:<pid>:<n>"), so the operator sees which client drives a session.
func clientName(owner string) string {
	parts := strings.Split(owner, ":")
	if len(parts) >= 2 && parts[0] == "mcp" && parts[1] != "" {
		return "mcp-" + parts[1]
	}
	return "mcp"
}

// Forward runs one call on the service as the connection's client. It is an mcp.Forwarder.
func (f *Front) Forward(ctx context.Context, c session.Caller, call *tools.Call) (*tools.Result, string) {
	l := f.link(c)
	stale := ""
	for attempt := 0; ; attempt++ {
		id, r, text := f.client(ctx, l, stale)
		if r != nil {
			return r, text
		}
		r, text = f.call(ctx, id, call)
		// A client the service does not know (it restarted, or the client expired) ran
		// nothing: a new client takes the call once.
		if attempt == 0 && r.Error != nil && r.Error.Code == httpapi.CodeClientUnknown {
			stale = id
			continue
		}
		return r, text
	}
}

// Disconnect ends the connection's client, which closes the sessions it still holds (released
// ones stay). It is the MCP server's OnDisconnect.
func (f *Front) Disconnect(ctx context.Context, c session.Caller) {
	f.mu.Lock()
	l := f.links[c.Owner]
	delete(f.links, c.Owner)
	f.mu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	l.ended = true
	id := l.id
	l.id = ""
	if l.stop != nil {
		close(l.stop)
		l.stop = nil
	}
	l.mu.Unlock()
	if id == "" {
		return
	}
	r, _, err := f.do(ctx, http.MethodDelete, "/v1/clients/"+url.PathEscape(id), "", nil, nil)
	switch {
	case err != nil:
		f.o.Logger.Warn("the service's client of this connection could not be ended; it expires when idle", "err", err)
	case r.Error != nil && r.Error.Code != httpapi.CodeClientUnknown:
		f.o.Logger.Warn("the service did not end this connection's client", "code", r.Error.Code)
	default:
		f.o.Logger.Debug("ended the service's client of this connection")
	}
}

// client returns the connection's client id, making one when there is none or when the one there
// is stale. A failure comes back as a result (with the service's text when it answered).
func (f *Front) client(ctx context.Context, l *link, stale string) (string, *tools.Result, string) {
	l.mu.Lock()
	id, ended := l.id, l.ended
	l.mu.Unlock()
	if ended {
		return "", tools.ErrorResult(action.Cancelled()), ""
	}
	if id != "" && id != stale {
		return id, nil, ""
	}
	l.mk.Lock()
	defer l.mk.Unlock()
	l.mu.Lock()
	id = l.id
	if id != "" && id == stale {
		l.forgetLocked(id)
		id = ""
	}
	l.mu.Unlock()
	if id != "" {
		return id, nil, ""
	}
	body, _ := json.Marshal(map[string]string{"name": l.name})
	r, text, err := f.do(ctx, http.MethodPost, "/v1/clients", "", body, nil)
	if err != nil {
		return "", f.unreachable(ctx, err), ""
	}
	if r.Error != nil {
		return "", r, text
	}
	var d struct {
		Client string `json:"client"`
		Owner  string `json:"owner"`
		IdleS  int    `json:"idle_timeout_s"`
	}
	raw, _ := r.Data.(json.RawMessage)
	if json.Unmarshal(raw, &d) != nil || d.Client == "" {
		return "", tools.ErrorResult(action.New(tools.CodeServiceUnavailable, "the background service did not make a client for this connection",
			"Ask the user to check the service with `reya-browser status`, then call again.")), ""
	}
	every := f.o.PingEvery
	if every <= 0 {
		every = max(time.Duration(d.IdleS)*time.Second/3, time.Second)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		// The connection ended while the client was being made: end it too.
		go f.end(d.Client)
		return "", tools.ErrorResult(action.Cancelled()), ""
	}
	l.id, l.stop = d.Client, make(chan struct{})
	go f.keepAlive(l, d.Client, every, l.stop)
	f.o.Logger.Debug("the service made a client for this connection", "owner", d.Owner)
	return d.Client, nil, ""
}

// forgetLocked drops id and stops its keep-alive. l.mu is held.
func (l *link) forgetLocked(id string) {
	if l.id != id {
		return
	}
	l.id = ""
	if l.stop != nil {
		close(l.stop)
		l.stop = nil
	}
}

func (f *Front) end(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _, _ = f.do(ctx, http.MethodDelete, "/v1/clients/"+url.PathEscape(id), "", nil, nil)
}

// keepAlive pings the client while the connection lives, so the service does not end it (and
// close its sessions) while the agent thinks. A client the service no longer knows is dropped;
// the next call makes a new one.
func (f *Front) keepAlive(l *link, id string, every time.Duration, stop chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		r, _, err := f.do(ctx, http.MethodPost, "/v1/clients/"+url.PathEscape(id)+"/ping", "", nil, nil)
		cancel()
		if err == nil && r.Error != nil && r.Error.Code == httpapi.CodeClientUnknown {
			l.mu.Lock()
			l.forgetLocked(id)
			l.mu.Unlock()
			return
		}
	}
}

// call sends one tool call and reads the answer, relaying progress as it comes.
func (f *Front) call(ctx context.Context, id string, call *tools.Call) (*tools.Result, string) {
	start := time.Now()
	r, text, err := f.do(ctx, http.MethodPost, "/v1/"+url.PathEscape(call.Tool), id, call.Args, call.Progress)
	if err != nil {
		return f.unreachable(ctx, err), ""
	}
	code := ""
	if r.Error != nil {
		code = string(r.Error.Code)
	}
	f.o.Logger.Debug("forwarded a call", "tool", call.Tool, "code", code, "ms", time.Since(start).Milliseconds())
	return r, text
}

// errNotRunning says nothing answers on the service's socket (or it never made its token).
var errNotRunning = errors.New("the background service is not running")

// errGone says the service stopped answering in the middle of an answer.
var errGone = errors.New("the background service stopped answering during the call")

// unreachable is the result of a call that got no answer.
func (f *Front) unreachable(ctx context.Context, err error) *tools.Result {
	var mismatch *versionError
	switch {
	case ctx.Err() != nil:
		return tools.ErrorResult(action.Cancelled())
	case errors.As(err, &mismatch):
		return tools.ErrorResult(action.New(tools.CodeServiceVersionMismatch, mismatch.msg,
			"Ask the user to restart the background service so it runs this program's version: `reya-browser stop`, then `reya-browser start`."))
	case errors.Is(err, errNotRunning):
		f.o.Logger.Warn("the background service is not running; calls fail until it is started")
		return tools.ErrorResult(action.New(tools.CodeServiceUnavailable, "the background service is not running",
			"Ask the user to start it with `reya-browser start`, then call again."))
	case errors.Is(err, errGone):
		f.o.Logger.Warn("the background service stopped answering during a call")
		return tools.ErrorResult(action.New(tools.CodeServiceUnavailable, errGone.Error(),
			"What the call did is unknown. Ask the user to check the service with `reya-browser status`; once it runs, take a new snapshot before acting again."))
	}
	f.o.Logger.Warn("the background service could not be reached", "err", err)
	return tools.ErrorResult(action.New(tools.CodeServiceUnavailable, "the background service could not be reached",
		"Ask the user to check it with `reya-browser status`, then call again."))
}

// versionError is an answer from a service this program cannot use.
type versionError struct{ msg string }

func (e *versionError) Error() string { return e.msg }

// do sends one request in the MCP format and returns the result with the service's text of it.
// An error means no usable answer came (see unreachable).
func (f *Front) do(ctx context.Context, method, path, client string, body []byte, progress func(float64, float64, string)) (*tools.Result, string, error) {
	tok, err := f.o.Token()
	if err != nil {
		if !f.reachable(ctx) {
			return nil, "", errNotRunning
		}
		return nil, "", fmt.Errorf("the agent token could not be read: %w", err)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path+"?format="+httpapi.FormatMCP, rd)
	if err != nil {
		return nil, "", err
	}
	hr.Header.Set("Authorization", "Bearer "+tok)
	hr.Header.Set("Accept", httpapi.MCPContentType)
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if client != "" {
		hr.Header.Set(httpapi.ClientHeader, client)
	}
	res, err := f.hc.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, "", errNotRunning
		}
		return nil, "", errGone
	}
	defer res.Body.Close()
	if v := strings.TrimSpace(res.Header.Get("X-RB-API")); v != strconv.Itoa(httpapi.API) {
		if v == "" {
			return nil, "", &versionError{"the program answering on the background service's socket does not say which API it speaks"}
		}
		return nil, "", &versionError{fmt.Sprintf("the background service speaks API version %s, this program %d", v, httpapi.API)}
	}
	br := bufio.NewReaderSize(res.Body, 64<<10)
	if res.Header.Get(httpapi.FormatHeader) != httpapi.FormatMCP {
		// Not the MCP format: an answer made before the request was read (a panic), or a
		// service older than this program.
		b, _ := io.ReadAll(io.LimitReader(br, maxLine))
		r, err := decodeEnvelope(b)
		if err != nil || !r.IsError() {
			return nil, "", &versionError{"the background service is older than this program and cannot serve MCP calls"}
		}
		return r, "", nil
	}
	for {
		line, err := readLine(br)
		if len(bytes.TrimSpace(line)) > 0 {
			var l httpapi.MCPLine
			if json.Unmarshal(line, &l) != nil {
				return nil, "", errGone
			}
			if l.Progress != nil {
				if progress != nil {
					progress(l.Progress.Progress, l.Progress.Total, l.Progress.Message)
				}
				continue
			}
			r, derr := decodeEnvelope(l.Result)
			if derr != nil {
				return nil, "", errGone
			}
			return r, l.Text, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", errGone
		}
	}
}

// reachable reports whether something answers on the service's socket.
func (f *Front) reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := f.o.Dial(ctx)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// readLine reads one line of at most maxLine bytes.
func readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > maxLine {
			return nil, errors.New("a line of the answer is too long")
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

// decodeEnvelope turns a JSON envelope back into a result: tool data stays the JSON the service
// wrote (so the structured copy is the same bytes), and a screenshot's image is restored.
func decodeEnvelope(b []byte) (*tools.Result, error) {
	var env struct {
		tools.Result
		Data  json.RawMessage `json:"data,omitempty"`
		Image *tools.Image    `json:"image,omitempty"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	r := env.Result
	if t := bytes.TrimSpace(env.Data); len(t) > 0 && string(t) != "null" {
		r.Data = json.RawMessage(t)
	}
	r.Image = env.Image
	if r.Error != nil {
		r.OK = false
	}
	return &r, nil
}
