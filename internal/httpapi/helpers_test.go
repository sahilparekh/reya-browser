package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const (
	agentTok = "agent-token-0123456789abcdef"
	opTok    = "operator-token-0123456789abcdef"
)

type echoParams struct {
	Text string `json:"text,omitempty" jsonschema:"Text to echo"`
}

type slowParams struct {
	MS  int    `json:"ms,omitempty" jsonschema:"How long to wait" min:"0" max:"600000"`
	Tag string `json:"tag,omitempty" jsonschema:"Reported when the call ends by cancellation"`
}

type callerKey struct{}

// slowEnded receives the tag of each tagged slow call that returned because it was cancelled.
var slowEnded = make(chan string, 64)

// slowStarted receives the tag of each tagged slow call when it starts.
var slowStarted = make(chan string, 64)

// fakeRegistry has an echo tool, a slow tool that waits for its time or cancellation, a tool
// that reports the caller it saw, a tool whose handler panics, and one whose result makes the
// renderer panic.
func fakeRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	r := tools.NewRegistry()
	r.MustRegister(&tools.ToolSpec{Name: "echo", Title: "Echo", Description: "Echo the text back.", Params: echoParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[echoParams](c.Args)
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Text: "echo " + p.Text, Data: map[string]any{"text": p.Text},
				Notices: []tools.Notice{{Type: "nav", Text: "went somewhere"}}}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "slow", Title: "Slow", Description: "Wait.", Params: slowParams{},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			p, _ := tools.Decode[slowParams](c.Args)
			if p.Tag != "" {
				slowStarted <- p.Tag
			}
			select {
			case <-ctx.Done():
				if p.Tag != "" {
					defer func() { slowEnded <- p.Tag }()
				}
				return nil, ctx.Err()
			case <-time.After(time.Duration(p.MS) * time.Millisecond):
			}
			return &tools.Result{OK: true, Text: "waited"}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "whoami", Title: "Who am I", Description: "Report the caller.", Params: echoParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			cl, _ := ctx.Value(callerKey{}).(session.Caller)
			return &tools.Result{OK: true, Data: map[string]any{"owner": c.Owner, "ctx": cl.Owner, "conn": cl.Conn != nil, "tenant": cl.Tenant}}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "boom", Title: "Boom", Description: "Panic.", Params: echoParams{},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) { panic("handler exploded SECRETPANIC") }})
	r.MustRegister(&tools.ToolSpec{Name: "badrender", Title: "Bad render", Description: "Break the renderer.", Params: echoParams{},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
			return &tools.Result{OK: true, Text: "PANIC-IN-RENDER"}, nil
		}})
	return r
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

// fixture is a server on a test HTTP server.
type fixture struct {
	t     *testing.T
	srv   *Server
	ts    *httptest.Server
	logs  *syncBuffer
	mu    sync.Mutex
	ended []session.Caller
}

func (f *fixture) endedCallers() []session.Caller {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]session.Caller(nil), f.ended...)
}

func newFixture(t *testing.T, mut func(*Options)) *fixture {
	t.Helper()
	f := &fixture{t: t, logs: &syncBuffer{}}
	o := Options{
		AgentToken: agentTok, OperatorToken: opTok, Registry: fakeRegistry(t), Version: "test",
		WithCaller: func(ctx context.Context, c session.Caller) context.Context {
			return context.WithValue(ctx, callerKey{}, c)
		},
		OnDisconnect: func(_ context.Context, c session.Caller) {
			f.mu.Lock()
			f.ended = append(f.ended, c)
			f.mu.Unlock()
		},
		Mask: func(s string) string { return strings.ReplaceAll(s, "TOPSECRET", "[secret:X]") },
		Render: func(r *tools.Result, m tools.Mode) string {
			if r.Text == "PANIC-IN-RENDER" {
				panic("renderer exploded")
			}
			return strings.ReplaceAll(tools.Render(r, m), "TOPSECRET", "[secret:X]")
		},
		Logger: slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mut != nil {
		mut(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	f.srv = s
	f.ts = httptest.NewServer(s)
	t.Cleanup(func() {
		f.ts.Close()
		s.Close()
	})
	return f
}

// req is one request to the fixture.
type req struct {
	method, path, body string
	token              string // "" sends none
	client             string
	ctype              string // "" means application/json when there is a body
	header             map[string]string
	host               string
	ctx                context.Context
}

type resp struct {
	status int
	header http.Header
	body   string
	env    envelope
}

// envelope is the result envelope as clients decode it.
type envelope struct {
	OK      bool            `json:"ok"`
	Session string          `json:"session"`
	Changed bool            `json:"changed"`
	Data    json.RawMessage `json:"data"`
	Notices []tools.Notice  `json:"notices"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	} `json:"error"`
}

func (f *fixture) do(q req) resp {
	f.t.Helper()
	r, err := f.send(q)
	if err != nil {
		f.t.Fatalf("%s %s: %v", q.method, q.path, err)
	}
	return r
}

func (f *fixture) send(q req) (resp, error) {
	var body io.Reader
	if q.body != "" {
		body = strings.NewReader(q.body)
	}
	ctx := q.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	r, err := http.NewRequestWithContext(ctx, q.method, f.ts.URL+q.path, body)
	if err != nil {
		return resp{}, err
	}
	if q.token != "" {
		r.Header.Set("Authorization", "Bearer "+q.token)
	}
	if q.client != "" {
		r.Header.Set(ClientHeader, q.client)
	}
	if q.body != "" {
		ct := q.ctype
		if ct == "" {
			ct = "application/json"
		}
		r.Header.Set("Content-Type", ct)
	}
	for k, v := range q.header {
		r.Header.Set(k, v)
	}
	if q.host != "" {
		r.Host = q.host
	}
	res, err := f.ts.Client().Do(r)
	if err != nil {
		return resp{}, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	out := resp{status: res.StatusCode, header: res.Header, body: string(b)}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(b, &out.env)
	}
	return out, nil
}

// client starts a client and returns its id.
func (f *fixture) client(name string) string {
	f.t.Helper()
	body := ""
	if name != "" {
		b, _ := json.Marshal(map[string]string{"name": name})
		body = string(b)
	}
	r := f.do(req{method: "POST", path: "/v1/clients", body: body, token: agentTok})
	if r.status != 200 || !r.env.OK {
		f.t.Fatalf("client handshake: %d %s", r.status, r.body)
	}
	var d struct {
		Client string `json:"client"`
		Owner  string `json:"owner"`
	}
	if err := json.Unmarshal(r.env.Data, &d); err != nil || d.Client == "" || !strings.HasPrefix(d.Owner, "api:") {
		f.t.Fatalf("client handshake data: %s", r.body)
	}
	return d.Client
}

// call runs a tool for a client.
func (f *fixture) call(client, tool, args string) resp {
	f.t.Helper()
	return f.do(req{method: "POST", path: "/v1/" + tool, body: args, token: agentTok, client: client})
}

func (r resp) code() string {
	if r.env.Error == nil {
		return ""
	}
	return r.env.Error.Code
}

// noCORS fails if a response carries any CORS header.
func noCORS(t *testing.T, r resp) {
	t.Helper()
	for k := range r.header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("CORS header %s sent", k)
		}
	}
}

// eventually polls cond until it holds or the timeout passes.
func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
