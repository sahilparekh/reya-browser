package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// hostPass is the value the end-to-end test hands over. It may appear in nothing the service
// sends or logs.
const hostPass = "H0st-Handed-Over-Http-58"

const e2eLogin = `<!doctype html><html><head><meta charset="utf-8"><title>Sign in</title></head><body>
<h1>Sign in to app.test</h1>
<form method="post" action="/e2e/session">
<label>Email <input name="email" type="email"></label>
<label>Password <input name="password" type="password"></label>
<button type="submit">Sign in</button>
</form></body></html>`

// e2eHTTP is the API on a real listener, over an engine that drives headless Chrome.
type e2eHTTP struct {
	t     *testing.T
	base  string
	svc   *runtime.Service
	logs  *syncBuffer
	seen  *syncBuffer // every response body and streamed byte
	posts chan map[string]string
	slow  time.Duration
	site  *testsite.Site
	srv   *Server
}

func startHTTPE2E(t *testing.T) *e2eHTTP {
	t.Helper()
	return startHTTPE2EWith(t, nil)
}

// startHTTPE2EWith is startHTTPE2E with the server's options changed by mut.
func startHTTPE2EWith(t *testing.T, mut func(*Options)) *e2eHTTP {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)

	site := testsite.Start(t)
	posts := make(chan map[string]string, 8)
	site.HandleFunc("app.test", "GET /e2e/login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, e2eLogin)
	})
	site.HandleFunc("app.test", "POST /e2e/session", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		posts <- map[string]string{"email": r.PostForm.Get("email"), "password": r.PostForm.Get("password")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// The page shows the password back, so the value reaches page text the agent reads.
		fmt.Fprintf(w, `<!doctype html><title>Welcome</title><h1>Welcome %s</h1><p>Your password is %s</p>`,
			r.PostForm.Get("email"), r.PostForm.Get("password"))
	})

	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Browser.Headless = "true"
	cfg.Secrets.Source = runtime.SourceHost
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	lo := chrometest.Options(t, site)
	headless := true
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, err := runtime.New(context.Background(), runtime.Options{
		Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Launch: lo, Headless: &headless, Logger: log,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	o := Options{AgentToken: agentTok, OperatorToken: opTok, Logger: log}
	if mut != nil {
		mut(&o)
	}
	srv, err := ForAgent(agent.New(svc), o)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	e := &e2eHTTP{t: t, base: "http://" + l.Addr().String(), svc: svc, logs: logs, seen: &syncBuffer{}, posts: posts, slow: 1, site: site, srv: srv}
	if os.Getenv("CI") != "" {
		e.slow = 3
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
		svc.Close(ctx)
		for name, s := range map[string]string{"a response": e.seen.String(), "the log": logs.String()} {
			if strings.Contains(s, hostPass) {
				t.Errorf("the handed-over value reached %s", name)
			}
		}
	})
	return e
}

func (e *e2eHTTP) do(ctx context.Context, method, path, token, client, body string) (int, envelope, string) {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	hr, _ := http.NewRequestWithContext(ctx, method, e.base+path, rd)
	hr.Header.Set("Authorization", "Bearer "+token)
	if client != "" {
		hr.Header.Set(ClientHeader, client)
	}
	if body != "" {
		hr.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(hr)
	if err != nil {
		return 0, envelope{}, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	e.seen.Write(b)
	var env envelope
	_ = json.Unmarshal(b, &env)
	return res.StatusCode, env, string(b)
}

func (e *e2eHTTP) client(name string) string {
	e.t.Helper()
	st, env, body := e.do(context.Background(), "POST", "/v1/clients", agentTok, "", `{"name":"`+name+`"}`)
	var d struct {
		Client string `json:"client"`
	}
	if st != 200 || json.Unmarshal(env.Data, &d) != nil || d.Client == "" {
		e.t.Fatalf("handshake: %d %s", st, body)
	}
	return d.Client
}

// must runs a tool that has to succeed and returns its envelope and body.
func (e *e2eHTTP) must(client, tool string, args any) (envelope, string) {
	e.t.Helper()
	b, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second*e.slow)
	defer cancel()
	st, env, body := e.do(ctx, "POST", "/v1/"+tool, agentTok, client, string(b))
	if st != 200 || !env.OK {
		e.t.Fatalf("%s %s: %d %s", tool, b, st, body)
	}
	return env, body
}

func TestEndToEndOverHTTP(t *testing.T) {
	e := startHTTPE2E(t)
	a, b := e.client("agent-a"), e.client("agent-b")

	env, _ := e.must(a, "open", map[string]any{"url": "https://app.test/e2e/login"})
	sess := env.Session
	if sess == "" {
		t.Fatal("open named no session")
	}

	// Stream the session's events while the agent works.
	sctx, stopStream := context.WithCancel(context.Background())
	defer stopStream()
	hr, _ := http.NewRequestWithContext(sctx, "GET", e.base+"/v1/sessions/"+sess+"/events?since=0", nil)
	hr.Header.Set("Authorization", "Bearer "+agentTok)
	hr.Header.Set(ClientHeader, a)
	res, err := http.DefaultClient.Do(hr)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("event stream: %v", err)
	}
	streamed := &syncBuffer{}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<22)
		for sc.Scan() {
			streamed.Write([]byte(sc.Text() + "\n"))
			e.seen.Write([]byte(sc.Text() + "\n"))
		}
	}()

	// The operator hands a secret over for this session; the agent token cannot.
	secrets := `[{"name":"HOST_PASS","value":"` + hostPass + `","domains":["app.test"]}]`
	if st, _, body := e.do(context.Background(), "PUT", "/v1/sessions/"+sess+"/secrets", agentTok, a, secrets); st != 403 {
		t.Fatalf("agent hand-over: %d %s", st, body)
	}
	st, henv, body := e.do(context.Background(), "PUT", "/v1/sessions/"+sess+"/secrets", opTok, "", secrets)
	if st != 200 || !henv.OK || !strings.Contains(string(henv.Data), `"HOST_PASS"`) || !strings.Contains(string(henv.Data), `"count":1`) {
		t.Fatalf("operator hand-over: %d %s", st, body)
	}

	// The agent types it by name; the page gets the value; the agent sees it masked.
	_, body = e.must(a, "fill", map[string]any{"fields": map[string]any{
		"input[name=email]": "ana@app.test", "input[name=password]": "<secret>HOST_PASS</secret>"},
		"submit": "button[type=submit]"})
	select {
	case p := <-e.posts:
		if p["password"] != hostPass || p["email"] != "ana@app.test" {
			t.Fatal("the page did not receive the handed-over value")
		}
	case <-time.After(30 * time.Second * e.slow):
		t.Fatalf("the form was not posted:\n%s", body)
	}
	e.must(a, "wait", map[string]any{"for": "text", "value": "Welcome ana@app.test", "timeout_ms": 20000 * int(e.slow)})
	_, body = e.must(a, "read", map[string]any{"format": "text"})
	if !strings.Contains(body, "[secret:HOST_PASS]") {
		t.Errorf("the page text does not show the value masked:\n%s", body)
	}

	// Another client cannot drive this session.
	if st, env, body := e.do(context.Background(), "POST", "/v1/snapshot", agentTok, b, `{"session":"`+sess+`"}`); st != 409 || env.Error == nil || env.Error.Code != "SESSION_LEASED" {
		// Reads may be allowed; a driving call is not.
		st, env, body = e.do(context.Background(), "POST", "/v1/click", agentTok, b, `{"session":"`+sess+`","target":"h1"}`)
		if st != 409 || env.Error == nil || env.Error.Code != "SESSION_LEASED" {
			t.Errorf("another client drove the session: %d %s", st, body)
		}
	}

	// A client that disconnects cancels its running call; the session is free again at once.
	cctx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		e.do(cctx, "POST", "/v1/wait", agentTok, a, `{"for":"text","value":"never on this page","timeout_ms":600000}`)
	}()
	time.Sleep(time.Second)
	cancel()
	<-waitDone
	start := time.Now()
	e.must(a, "snapshot", map[string]any{})
	if d := time.Since(start); d > 20*time.Second*e.slow {
		t.Errorf("the session stayed busy %s after the cancelled call", d)
	}

	// Ending the client closes its session.
	if st, _, body := e.do(context.Background(), "DELETE", "/v1/clients/"+a, agentTok, "", ""); st != 200 {
		t.Fatalf("end client: %d %s", st, body)
	}
	select {
	case <-streamDone:
	case <-time.After(30 * time.Second):
		t.Error("the event stream did not end with its client")
	}
	_, lenv, _ := e.do(context.Background(), "GET", "/v1/sessions", agentTok, b, "")
	if strings.Contains(string(lenv.Data), `"name":"`+sess+`"`) && !strings.Contains(string(lenv.Data), `"state":"closed"`) {
		t.Errorf("the ended client's session is still open: %s", lenv.Data)
	}
	if !strings.Contains(streamed.String(), "data: ") || !strings.Contains(streamed.String(), `"session":"`) {
		t.Errorf("no events were streamed:\n%s", streamed.String())
	}
}
