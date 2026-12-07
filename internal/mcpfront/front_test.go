package mcpfront_test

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
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/mcpfront"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const (
	agentTok = "agent-token-0123456789abcdef"
	opTok    = "operator-token-0123456789abcdef"
)

type textParams struct {
	Text string `json:"text,omitempty" jsonschema:"Text"`
}

type slowParams struct {
	MS  int    `json:"ms,omitempty" jsonschema:"How long to wait" min:"0" max:"600000"`
	Tag string `json:"tag,omitempty" jsonschema:"Reported when the call ends by cancellation"`
}

type callerKey struct{}

var (
	slowStarted = make(chan string, 16)
	slowEnded   = make(chan string, 16)
)

// registry is the set of tools both servers know. Results carry a secret (TOPSECRET) the
// renderers mask, text, data with characters JSON escapes, notices, an image and errors.
func registry() *tools.Registry {
	r := tools.NewRegistry()
	r.MustRegister(&tools.ToolSpec{Name: "echo", Title: "Echo", Description: "Echo.", Params: textParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[textParams](c.Args)
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Session: "s1", Tab: "t1", URL: "https://a.test/?q=<x>&y", Title: "A <b> & TOPSECRET",
				Changed: true, Cursor: 7, Text: "echo " + p.Text + " TOPSECRET",
				Notices:  []tools.Notice{{Seq: 3, Type: "tab.opened", Tab: "t2", Text: "popup <TOPSECRET>"}},
				Snapshot: &tools.Snapshot{Kind: "diff", Refs: 2, Text: "- button \"Go\" @e1\nerror looking line", Truncated: true}}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "data", Title: "Data", Description: "Structured data.", Params: textParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
			return &tools.Result{OK: true, Data: struct {
				Zeta  string   `json:"zeta"`
				Alpha []string `json:"alpha"`
				HTML  string   `json:"html"`
			}{"last", []string{"x", "TOPSECRET"}, "<a href='x'>&amp;</a>"},
				Artifacts: []tools.Artifact{{Kind: "download", ID: "d1", Path: "/tmp/f.pdf", Bytes: 12, MIME: "application/pdf"}}}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "fail", Title: "Fail", Description: "Fail.", Params: textParams{},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
			return &tools.Result{Session: "s1", Tab: "t1", Error: action.New("STALE_REF", "@e9 is not a ref of TOPSECRET", "Take a new snapshot.")}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "shot", Title: "Shot", Description: "Screenshot.", Params: textParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
			return &tools.Result{OK: true, Tab: "t1", Data: map[string]any{"width": 2},
				Image: &tools.Image{MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\nfake")}}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "slow", Title: "Slow", Description: "Wait, reporting progress.", Params: slowParams{},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			p, _ := tools.Decode[slowParams](c.Args)
			if p.Tag != "" {
				slowStarted <- p.Tag
			}
			c.Report(1, 3, "waiting for a person TOPSECRET")
			c.Report(2, 3, "still waiting")
			select {
			case <-ctx.Done():
				if p.Tag != "" {
					defer func() { slowEnded <- p.Tag }()
				}
				return nil, ctx.Err()
			case <-time.After(time.Duration(p.MS) * time.Millisecond):
			}
			return &tools.Result{OK: true, Text: "handed back"}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "whoami", Title: "Who", Description: "Report the caller.", Params: textParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			cl, _ := ctx.Value(callerKey{}).(session.Caller)
			return &tools.Result{OK: true, Text: cl.Owner}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "person", Title: "Person", Description: "For a person.", Params: textParams{}, HumanOnly: true,
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) { return &tools.Result{OK: true}, nil }})
	return r
}

func mask(s string) string { return strings.ReplaceAll(s, "TOPSECRET", "[secret:X]") }

// service is a real HTTP API server on a fake registry: what the background service serves.
type service struct {
	srv   *httpapi.Server
	ts    *httptest.Server
	mu    sync.Mutex
	ended []string
}

func (s *service) endedOwners() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ended...)
}

func startService(t *testing.T, idle time.Duration) *service {
	t.Helper()
	s := &service{}
	srv, err := httpapi.New(httpapi.Options{
		AgentToken: agentTok, OperatorToken: opTok, Registry: registry(), Version: "test",
		Render: func(r *tools.Result, m tools.Mode) string { return mask(tools.Render(r, m)) },
		Mask:   mask,
		WithCaller: func(ctx context.Context, c session.Caller) context.Context {
			return context.WithValue(ctx, callerKey{}, c)
		},
		OnDisconnect: func(_ context.Context, c session.Caller) {
			s.mu.Lock()
			s.ended = append(s.ended, c.Owner)
			s.mu.Unlock()
		},
		ClientIdle: idle,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.srv, s.ts = srv, httptest.NewServer(srv)
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *service) stop() {
	s.ts.Close()
	s.srv.Close()
}

// dialer dials whatever address is current; "" is a service that does not run.
type dialer struct{ addr atomic.Value }

func (d *dialer) set(addr string) { d.addr.Store(addr) }

func (d *dialer) dial(ctx context.Context) (net.Conn, error) {
	a, _ := d.addr.Load().(string)
	if a == "" {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: errors.New("no such file or directory")}
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", a)
}

type opts struct {
	tools, prefix string
	structured    bool
	pingEvery     time.Duration
	token         func() (string, error)
}

func frontServer(t *testing.T, d *dialer, o opts, log io.Writer) *mcp.Server {
	t.Helper()
	if log == nil {
		log = io.Discard
	}
	tok := o.token
	if tok == nil {
		tok = func() (string, error) { return agentTok, nil }
	}
	fr := mcpfront.New(mcpfront.Options{Dial: d.dial, Token: tok, PingEvery: o.pingEvery,
		Logger: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	srv, err := mcp.New(mcp.Options{Registry: registry(), Forward: fr.Forward, OnDisconnect: fr.Disconnect,
		Version: "test", Instructions: mcp.Instructions, Tools: o.tools, Prefix: o.prefix, Structured: o.structured})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func ownServer(t *testing.T, o opts) *mcp.Server {
	t.Helper()
	srv, err := mcp.New(mcp.Options{Registry: registry(),
		Render:     func(r *tools.Result) string { return mask(tools.Render(r, tools.ModeText)) },
		RenderJSON: func(r *tools.Result) string { return mask(tools.Render(r, tools.ModeJSON)) },
		Mask:       mask,
		WithCaller: func(ctx context.Context, c session.Caller) context.Context {
			return context.WithValue(ctx, callerKey{}, c)
		},
		Version: "test", Instructions: mcp.Instructions, Tools: o.tools, Prefix: o.prefix, Structured: o.structured})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// conn is an MCP client on pipes.
type conn struct {
	t    *testing.T
	in   io.WriteCloser
	mu   sync.Mutex
	got  map[string]chan []byte
	note chan []byte
	done chan error
}

func connect(t *testing.T, srv *mcp.Server) *conn {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &conn{t: t, in: inW, got: map[string]chan []byte{}, note: make(chan []byte, 64), done: make(chan error, 1)}
	go func() {
		c.done <- srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 1<<24)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.Unmarshal(line, &m)
			if m.Method != "" {
				c.note <- line
				continue
			}
			c.ch(string(m.ID)) <- line
		}
	}()
	t.Cleanup(func() { _ = inW.Close() })
	c.send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	c.reply(0)
	return c
}

func (c *conn) ch(id string) chan []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.got[id] == nil {
		c.got[id] = make(chan []byte, 1)
	}
	return c.got[id]
}

func (c *conn) send(s string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, s+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *conn) reply(id int) []byte {
	c.t.Helper()
	select {
	case b := <-c.ch(fmt.Sprint(id)):
		return b
	case <-time.After(20 * time.Second):
		c.t.Fatalf("no answer to %d", id)
		return nil
	}
}

func (c *conn) call(id int, name, args string) []byte {
	c.t.Helper()
	c.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args))
	return c.reply(id)
}

// close ends the connection and waits until the server has returned.
func (c *conn) close() {
	c.t.Helper()
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(20 * time.Second):
		c.t.Fatal("the server did not return after the input closed")
	}
}

type result struct {
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func decode(t *testing.T, b []byte) result {
	t.Helper()
	var m struct {
		Result result `json:"result"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return m.Result
}

// Initialize, the tool list and every kind of result are the same bytes through the front as from
// a server that runs the tools itself: text, notices, snapshot, errors with hints, an image, data,
// structured content, masked secrets, the tool filter, the prefix, unknown and human-only tools.
func TestFrontAnswersAsTheInProcessServer(t *testing.T) {
	svc := startService(t, 0)
	d := &dialer{}
	d.set(svc.ts.Listener.Addr().String())
	for _, o := range []opts{
		{structured: true, tools: "echo,data,fail,shot,slow,person", prefix: "rb_"},
		{},
	} {
		t.Run(fmt.Sprintf("structured=%v prefix=%q", o.structured, o.prefix), func(t *testing.T) {
			own := connect(t, ownServer(t, o))
			front := connect(t, frontServer(t, d, o, nil))
			for i, method := range []string{`"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"t"}}`, `"tools/list"`, `"ping"`} {
				msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%s}`, 100+i, method)
				own.send(msg)
				front.send(msg)
				if a, b := own.reply(100+i), front.reply(100+i); !bytes.Equal(a, b) {
					t.Errorf("%s differs:\nown   %s\nfront %s", method, a, b)
				}
			}
			calls := []struct{ name, args string }{
				{"echo", `{"text":"hi <there>"}`},
				{"echo", `{"text":5}`},              // the schema refuses it
				{"echo", `{"text":"a","text":"b"}`}, // a member twice
				{"echo", `{"nope":1}`},
				{"data", `{}`},
				{"data", `null`},
				{"fail", `{}`},
				{"shot", `{}`},
				{"slow", `{"ms":1}`},
				{"whoami", `{}`}, // turned off by the filter in the first run
				{"nosuchtool", `{}`},
				{"person", `{}`},
			}
			for i, c := range calls {
				name := o.prefix + c.name
				a, b := own.call(i+1, name, c.args), front.call(i+1, name, c.args)
				if c.name == "whoami" && o.tools == "" {
					continue // the owners differ by design
				}
				if !bytes.Equal(a, b) {
					t.Errorf("%s %s differs:\nown   %s\nfront %s", name, c.args, a, b)
				}
				if bytes.Contains(b, []byte("TOPSECRET")) {
					t.Errorf("%s: a secret reached the client: %s", name, b)
				}
			}
			if o.prefix != "" {
				// A name without the prefix is refused before anything is forwarded.
				if a, b := own.call(50, "echo", `{}`), front.call(50, "echo", `{}`); !bytes.Equal(a, b) {
					t.Errorf("unprefixed name differs:\nown   %s\nfront %s", a, b)
				}
			}
		})
	}
	// The screenshot really is an image block, and errors are tool errors with the code first.
	front := connect(t, frontServer(t, d, opts{structured: true}, nil))
	r := decode(t, front.call(1, "shot", `{}`))
	if len(r.Content) != 2 || r.Content[1].Type != "image" || r.Content[1].MimeType != "image/png" || r.IsError ||
		bytes.Contains(r.StructuredContent, []byte(`"image"`)) {
		t.Fatalf("screenshot: %+v %s", r, r.StructuredContent)
	}
	r = decode(t, front.call(2, "fail", `{}`))
	if !r.IsError || !strings.HasPrefix(r.Content[0].Text, "error STALE_REF: @e9 is not a ref of [secret:X] — hint: Take a new snapshot.") ||
		!strings.Contains(string(r.StructuredContent), `"code":"STALE_REF"`) {
		t.Fatalf("error: %+v", r)
	}
}

// A long call relays the service's progress (masked by the service) and stops on the service
// when the client cancels it; the cancelled call gets no answer.
func TestFrontProgressAndCancellation(t *testing.T) {
	svc := startService(t, 0)
	d := &dialer{}
	d.set(svc.ts.Listener.Addr().String())
	front := connect(t, frontServer(t, d, opts{}, nil))
	front.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow","arguments":{"ms":600000,"tag":"cancel-me"},"_meta":{"progressToken":"p7"}}}`)
	select {
	case <-slowStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not reach the service")
	}
	var notes []string
	for len(notes) < 2 {
		select {
		case b := <-front.note:
			notes = append(notes, string(b))
		case <-time.After(10 * time.Second):
			t.Fatalf("progress: %v", notes)
		}
	}
	if !strings.Contains(notes[0], `"progressToken":"p7"`) || !strings.Contains(notes[0], `"message":"waiting for a person [secret:X]"`) ||
		!strings.Contains(notes[0], `"total":3`) || !strings.Contains(notes[1], `"progress":2`) {
		t.Fatalf("progress notifications: %v", notes)
	}
	front.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
	select {
	case tag := <-slowEnded:
		if tag != "cancel-me" {
			t.Fatalf("ended %q", tag)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call on the service was not cancelled")
	}
	// No answer for the cancelled call; the connection still works.
	if r := decode(t, front.call(8, "echo", `{}`)); r.IsError {
		t.Fatalf("after the cancel: %+v", r)
	}
	select {
	case b := <-front.ch("7"):
		t.Fatalf("the cancelled call was answered: %s", b)
	default:
	}
	// Without a progress token nothing is sent.
	if r := decode(t, front.call(9, "slow", `{"ms":1}`)); r.IsError {
		t.Fatalf("slow: %+v", r)
	}
	select {
	case b := <-front.note:
		t.Fatalf("progress without a token: %s", b)
	case <-time.After(200 * time.Millisecond):
	}
}

// No service: each call fails with SERVICE_UNAVAILABLE naming the command to run, and the
// connection keeps serving. Once the service runs, calls work; when it restarts, the front makes a
// new client and the call goes through.
func TestFrontServiceDownThenUp(t *testing.T) {
	d := &dialer{}
	var logs syncBuffer
	tokenErr := atomic.Bool{}
	tokenErr.Store(true)
	front := connect(t, frontServer(t, d, opts{token: func() (string, error) {
		if tokenErr.Load() {
			return "", errors.New("server.api_token_file: the token file does not exist")
		}
		return agentTok, nil
	}}, &logs))
	for i := 1; i <= 2; i++ {
		r := decode(t, front.call(i, "echo", `{}`))
		if !r.IsError || r.Content[0].Text != "error SERVICE_UNAVAILABLE: the background service is not running — hint: Ask the user to start it with `reya-browser start`, then call again." {
			t.Fatalf("down: %+v", r)
		}
	}
	tokenErr.Store(false)
	if r := decode(t, front.call(3, "echo", `{}`)); !r.IsError || !strings.Contains(r.Content[0].Text, "SERVICE_UNAVAILABLE") {
		t.Fatalf("down with a token: %+v", r)
	}

	svc := startService(t, 0)
	d.set(svc.ts.Listener.Addr().String())
	r := decode(t, front.call(4, "whoami", `{}`))
	if r.IsError || !strings.HasPrefix(r.Content[0].Text, "ok\n") || !strings.Contains(r.Content[0].Text, "api:mcp-t:") {
		t.Fatalf("up: %+v", r)
	}

	// The service stops mid-connection, then comes back: a new service with no client of ours.
	svc.stop()
	if r := decode(t, front.call(5, "echo", `{}`)); !r.IsError || !strings.Contains(r.Content[0].Text, "SERVICE_UNAVAILABLE") {
		t.Fatalf("stopped: %+v", r)
	}
	svc2 := startService(t, 0)
	d.set(svc2.ts.Listener.Addr().String())
	r = decode(t, front.call(6, "whoami", `{}`))
	if r.IsError || !strings.Contains(r.Content[0].Text, "api:mcp-t:") {
		t.Fatalf("back: %+v", r)
	}
	if strings.Contains(logs.String(), "echo") {
		t.Errorf("the log names call contents:\n%s", logs.String())
	}
}

// The service stops while a call runs: the call fails with SERVICE_UNAVAILABLE.
func TestFrontServiceStopsDuringACall(t *testing.T) {
	svc := startService(t, 0)
	d := &dialer{}
	d.set(svc.ts.Listener.Addr().String())
	front := connect(t, frontServer(t, d, opts{}, nil))
	front.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{"ms":600000,"tag":"stopped"}}}`)
	<-slowStarted
	svc.ts.CloseClientConnections()
	r := decode(t, front.reply(1))
	if !r.IsError || !strings.HasPrefix(r.Content[0].Text, "error SERVICE_UNAVAILABLE: the background service stopped answering during the call") {
		t.Fatalf("stopped mid-call: %+v", r)
	}
	<-slowEnded
}

// A service that speaks another API version, or one too old for the MCP format, is refused with
// SERVICE_VERSION_MISMATCH.
func TestFrontVersionMismatch(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"newer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RB-API", "2")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"changed":false,"data":{"client":"c_1"}}`)
		},
		"older": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RB-API", "1")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"changed":false,"data":{"client":"c_1","idle_timeout_s":900}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(h)
			defer ts.Close()
			d := &dialer{}
			d.set(ts.Listener.Addr().String())
			front := connect(t, frontServer(t, d, opts{}, nil))
			r := decode(t, front.call(1, "echo", `{}`))
			if !r.IsError || !strings.HasPrefix(r.Content[0].Text, "error SERVICE_VERSION_MISMATCH: ") ||
				!strings.Contains(r.Content[0].Text, "`reya-browser stop`, then `reya-browser start`") {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// Each connection is its own client of the service with its own owner, stable while it lives
// (kept alive across idle time); ending the connection ends the client, which is where the service
// closes the sessions it holds.
func TestFrontOwnersAndEndOfConnection(t *testing.T) {
	svc := startService(t, 600*time.Millisecond)
	d := &dialer{}
	d.set(svc.ts.Listener.Addr().String())
	srv := frontServer(t, d, opts{pingEvery: 100 * time.Millisecond}, nil)
	a, b := connect(t, srv), connect(t, srv)
	whoami := func(c *conn, id int) string {
		t.Helper()
		r := decode(t, c.call(id, "whoami", `{}`))
		if r.IsError {
			t.Fatalf("whoami: %+v", r)
		}
		return strings.TrimSpace(strings.TrimPrefix(r.Content[0].Text, "ok\n"))
	}
	oa, ob := whoami(a, 1), whoami(b, 1)
	if oa == ob || !strings.HasPrefix(oa, "api:mcp-t:") || !strings.HasPrefix(ob, "api:mcp-t:") {
		t.Fatalf("owners: %q %q", oa, ob)
	}
	// Idle for longer than the service's client idle time: the keep-alive holds the client.
	time.Sleep(1500 * time.Millisecond)
	if again := whoami(a, 2); again != oa {
		t.Fatalf("the owner changed while the connection lived: %q then %q", oa, again)
	}
	if ended := svc.endedOwners(); len(ended) != 0 {
		t.Fatalf("clients ended while their connections lived: %v", ended)
	}
	a.close()
	if ended := svc.endedOwners(); len(ended) != 1 || ended[0] != oa {
		t.Fatalf("ending connection a ended %v, want [%s]", ended, oa)
	}
	if again := whoami(b, 2); again != ob {
		t.Fatalf("b changed owner: %q then %q", ob, again)
	}
	b.close()
	if ended := svc.endedOwners(); len(ended) != 2 || ended[1] != ob {
		t.Fatalf("ended: %v", ended)
	}
}

// A connection that never made a call ends without asking the service anything.
func TestFrontConnectionWithoutCalls(t *testing.T) {
	svc := startService(t, 0)
	d := &dialer{}
	d.set(svc.ts.Listener.Addr().String())
	c := connect(t, frontServer(t, d, opts{}, nil))
	c.close()
	if ended := svc.endedOwners(); len(ended) != 0 {
		t.Fatalf("ended: %v", ended)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
