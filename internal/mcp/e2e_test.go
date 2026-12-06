package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Secret values the end-to-end tests type. None of them may appear in anything the server
// sends or logs.
const (
	appPass  = "Corr3ct-Horse-Battery-71"
	evilPass = "Ev1l-Only-Secret-Value-55"
	hostPass = "H0st-Handed-Over-Value-38"
)

var secretValues = []string{appPass, evilPass, hostPass}

func slow() time.Duration {
	if os.Getenv("CI") != "" {
		return 3
	}
	return 1
}

// e2e is one MCP connection to a real engine with a real headless Chrome.
type e2e struct {
	t       *testing.T
	c       *client
	svc     *runtime.Service
	site    *testsite.Site
	done    <-chan error
	logs    *syncBuffer
	all     *syncBuffer // every byte the server wrote
	posted  *postLog
	nextID  float64
	outR    *io.PipeReader
	timeout time.Duration
	ownerID *atomic.Value
}

// owner is the connection's lease owner id, fixed when it initialized.
func (e *e2e) owner() string {
	s, _ := e.ownerID.Load().(string)
	if s == "" {
		e.t.Fatal("the connection has no owner yet")
	}
	return s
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

// postLog records the form posts the test site received, per host.
type postLog struct {
	mu   sync.Mutex
	byHS map[string][]map[string]string
}

func (p *postLog) add(host string, v map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byHS[host] = append(p.byHS[host], v)
}

func (p *postLog) get(host string) []map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]string(nil), p.byHS[host]...)
}

const loginPage = `<!doctype html><html><head><meta charset="utf-8"><title>Sign in</title></head><body>
<h1>Sign in to %s</h1>
<form method="post" action="/e2e/session">
<label>Email <input name="email" type="email"></label>
<label>Password <input name="password" type="password"></label>
<label><input name="remember" type="checkbox" value="yes"> Remember me</label>
<button type="submit">Sign in</button>
</form></body></html>`

const threePage = `<!doctype html><html><head><meta charset="utf-8"><title>Three fields</title></head><body>
<form onsubmit="event.preventDefault()">
<label>Account <input id="account"></label>
<label>Partner key <input id="partner" type="password"></label>
<label>Password <input id="pw" type="password"></label>
</form></body></html>`

// startE2E serves MCP from an engine whose sessions run headless Chrome against the test site.
func startE2E(t *testing.T, source string) *e2e {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)

	site := testsite.Start(t)
	posted := &postLog{byHS: map[string][]map[string]string{}}
	for _, host := range []string{"app.test", "evil.test"} {
		host := host
		site.HandleFunc(host, "GET /e2e/login", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, loginPage, host)
		})
		site.HandleFunc(host, "POST /e2e/session", func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			posted.add(host, map[string]string{"email": r.PostForm.Get("email"), "password": r.PostForm.Get("password"),
				"remember": r.PostForm.Get("remember")})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><title>Welcome</title><h1>Welcome %s</h1><p>Signed in.</p>`, r.PostForm.Get("email"))
		})
		site.HandleFunc(host, "GET /e2e/three", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, threePage)
		})
	}
	site.HandleFunc("app.test", "GET /tabs/files/report.csv", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
		fmt.Fprint(w, "invoice,total\n42,99.50\n")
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
	cfg.Secrets.Source = source
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	var v *vault.Vault
	if source != runtime.SourceHost && source != runtime.SourceOff {
		key := bytes.Repeat([]byte{7}, 32)
		var err error
		v, err = vault.Open(filepath.Join(root, "vault"), vault.Options{Sources: []vault.KeySource{vault.NewStaticKeySource("test", key)},
			Create: true, Scratch: true, Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = v.Close() })
		put := func(name, value string, domains ...string) {
			if _, err := v.Put(vault.PutRequest{Name: name, Value: []byte(value), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
				t.Fatal(err)
			}
		}
		put("APP_PASS", appPass, "app.test")
		put("EVIL_ONLY", evilPass, "evil.test")
	}

	lo := chrometest.Options(t, site)
	headless := true
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := context.Background()
	svc, err := runtime.New(ctx, runtime.Options{
		Config: cfg, Dirs: dirs, Version: "test", Vault: v, NoVault: v == nil, Launch: lo, Headless: &headless, Logger: log,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		svc.Close(cctx)
	})
	ag := agent.New(svc)
	reg, err := ag.Registry()
	if err != nil {
		t.Fatal(err)
	}
	var owner atomic.Value
	srv, err := New(Options{
		Registry:     reg,
		Render:       func(r *tools.Result) string { return ag.Render(r, tools.ModeText) },
		RenderJSON:   func(r *tools.Result) string { return ag.Render(r, tools.ModeJSON) },
		Mask:         svc.Mask,
		WithCaller:   agent.WithCaller,
		OnDisconnect: ag.Disconnect,
		Version:      "test",
		Instructions: Instructions,
		Structured:   true,
		Logger:       log,
		OnInitialize: func(_ context.Context, c session.Caller) { owner.Store(c.Owner) },
	})
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	all := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, io.MultiWriter(outW, all))
		_ = outW.Close()
	}()
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	e := &e2e{t: t, c: &client{t: t, in: inW, out: sc}, outR: outR, svc: svc, site: site, done: done, logs: logs, all: all,
		posted: posted, timeout: 90 * time.Second * slow(), ownerID: &owner}
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Error("the server did not stop after its input closed")
		}
		e.assertNoLeak()
	})
	e.c.send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`)
	e.c.reply(0)
	e.c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return e
}

// call invokes a tool and returns its text and whether it failed.
func (e *e2e) call(tool string, args any) (string, bool) {
	e.t.Helper()
	e.nextID++
	id := e.nextID
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	e.c.send(string(b))
	// A call that never answers closes the stream, which fails the read below.
	timer := time.AfterFunc(e.timeout, func() { _ = e.outR.CloseWithError(fmt.Errorf("%s did not answer within %s", tool, e.timeout)) })
	defer timer.Stop()
	start := time.Now()
	m, _ := e.c.reply(id)
	text, isErr := resultText(e.t, m)
	if os.Getenv("E2E_TRACE") != "" {
		e.t.Logf("%s %s (%s) →\n%s", tool, b, time.Since(start).Round(time.Millisecond), text)
	}
	return text, isErr
}

// listed returns the names tools/list advertises.
func (e *e2e) listed() map[string]bool {
	e.t.Helper()
	e.nextID++
	id := e.nextID
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/list"})
	e.c.send(string(b))
	m, _ := e.c.reply(id)
	var res struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	raw, _ := json.Marshal(m["result"])
	if err := json.Unmarshal(raw, &res); err != nil {
		e.t.Fatal(err)
	}
	out := map[string]bool{}
	for _, t := range res.Tools {
		out[t.Name] = true
	}
	return out
}

// must invokes a tool that has to succeed.
func (e *e2e) must(tool string, args any) string {
	e.t.Helper()
	text, isErr := e.call(tool, args)
	if isErr {
		e.t.Fatalf("%s %v failed:\n%s", tool, args, text)
	}
	return text
}

// assertNoLeak fails if a secret value appears in anything the server sent or logged.
func (e *e2e) assertNoLeak() {
	e.t.Helper()
	out, logs := e.all.String(), e.logs.String()
	for _, v := range secretValues {
		if strings.Contains(out, v) {
			e.t.Errorf("a secret value reached the client")
		}
		if strings.Contains(logs, v) {
			e.t.Errorf("a secret value reached the log")
		}
	}
}

var refLine = regexp.MustCompile(`(?m)^\s*(\S+) "([^"]*)".*?(@e\d+)`)

// ref finds the ref of the element with role and name in a snapshot text.
func ref(t *testing.T, text, role, name string) string {
	t.Helper()
	for _, m := range refLine.FindAllStringSubmatch(text, -1) {
		if m[1] == role && m[2] == name {
			return m[3]
		}
	}
	t.Fatalf("no %s %q in:\n%s", role, name, text)
	return ""
}

func url(host, path string) string { return "https://" + host + path }

func TestEndToEndAgentFlows(t *testing.T) {
	e := startE2E(t, runtime.SourceVault)

	// Open and snapshot.
	text := e.must("open", map[string]any{"url": url("app.test", "/e2e/login")})
	if !strings.Contains(text, "Sign in to app.test") || !strings.Contains(text, "session.created") {
		t.Fatalf("open:\n%s", text)
	}
	snap := e.must("snapshot", map[string]any{})
	email, pw := ref(t, snap, "textbox", "Email"), ref(t, snap, "textbox", "Password")
	remember, submit := ref(t, snap, "checkbox", "Remember me"), ref(t, snap, "button", "Sign in")

	// A login form in one call: a username, a secret password, a checkbox, then submit.
	text = e.must("fill", map[string]any{"fields": map[string]any{email: "ana@app.test", pw: "<secret>APP_PASS</secret>", remember: true},
		"submit": submit})
	if !strings.Contains(text, "Welcome ana@app.test") {
		t.Fatalf("fill and submit:\n%s", text)
	}
	posts := e.posted.get("app.test")
	if len(posts) != 1 || posts[0]["password"] != appPass || posts[0]["email"] != "ana@app.test" || posts[0]["remember"] != "yes" {
		t.Fatalf("the page did not receive the form as filled: %d posts", len(posts))
	}

	// The network log has the post, with its body masked.
	text = e.must("network", map[string]any{"action": "list", "filter": map[string]any{"scope": "session", "method": "POST"}})
	m := regexp.MustCompile(`\b(r\d+)\b.*POST.*e2e/session`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("network list has no form post:\n%s", text)
	}
	text = e.must("network", map[string]any{"action": "get", "id": m[1], "body": true})
	if !strings.Contains(text, "e2e/session") {
		t.Fatalf("network get:\n%s", text)
	}
	e.must("console", map[string]any{"level": "error"})

	// Popup sign-in between app.test and idp.test.
	e.must("open", map[string]any{"url": url("app.test", "/tabs/login.html")})
	snap = e.must("snapshot", map[string]any{})
	text = e.must("click", map[string]any{"target": ref(t, snap, "button", "Sign in with IdP")})
	if !strings.Contains(text, "Allow") {
		t.Fatalf("the popup was not followed:\n%s", text)
	}
	text = e.must("click", map[string]any{"target": ref(t, text, "button", "Allow")})
	e.must("wait", map[string]any{"for": "text", "value": "Signed in as ana@idp.test", "timeout_ms": 15000 * int(slow())})
	tabsText := e.must("tabs", map[string]any{"action": "list"})
	if strings.Contains(tabsText, "idp.test") {
		t.Errorf("the popup is still open:\n%s", tabsText)
	}

	// A confirm dialog waits for the agent.
	e.must("open", map[string]any{"url": url("app.test", "/tabs/dialogs.html")})
	snap = e.must("snapshot", map[string]any{})
	text = e.must("click", map[string]any{"target": ref(t, snap, "button", "Delete")})
	if !strings.Contains(text, "Delete invoice #42?") {
		t.Fatalf("no dialog notice:\n%s", text)
	}
	text = e.must("dialog", map[string]any{"action": "list"})
	id := regexp.MustCompile(`\b(j\d+)\b`).FindString(text)
	if id == "" {
		t.Fatalf("dialog list:\n%s", text)
	}
	e.must("dialog", map[string]any{"action": "accept", "id": id})
	e.must("wait", map[string]any{"for": "text", "value": "confirmed", "timeout_ms": 10000 * int(slow())})

	// A download.
	e.must("open", map[string]any{"url": url("app.test", "/tabs/download.html")})
	snap = e.must("snapshot", map[string]any{})
	e.must("click", map[string]any{"target": ref(t, snap, "link", "Export CSV")})
	text = e.must("wait", map[string]any{"for": "download", "timeout_ms": 20000 * int(slow())})
	pathRE := `(/\S+report[^\s]*\.csv)`
	if goruntime.GOOS == "windows" {
		pathRE = `([A-Za-z]:\\\S+report[^\s]*\.csv)` // a drive path, not the URL's "//host/..."
	}
	pm := regexp.MustCompile(pathRE).FindStringSubmatch(text)
	if pm == nil {
		t.Fatalf("no download path:\n%s", text)
	}
	if b, err := os.ReadFile(pm[1]); err != nil || !strings.Contains(string(b), "42,99.50") {
		t.Fatalf("downloaded file: %q, %v", b, err)
	}
	e.must("downloads", map[string]any{"action": "list"})

	// Read, eval, events, sessions, secrets.
	text = e.must("read", map[string]any{"format": "links"})
	if !strings.Contains(text, "Export CSV") {
		t.Errorf("read links:\n%s", text)
	}
	// A secret was typed on app.test in this session: eval stays refused on the site (and in the
	// tab that showed it, wherever it goes). That tab also showed an evil.test frame and the idp.test
	// popup, so those sites are covered too, even in a new tab. Another session is not affected.
	if text, isErr := e.call("eval", map[string]any{"expression": "document.title"}); !isErr || !strings.Contains(text, "SECRET_EVALUATE_BLOCKED") {
		t.Errorf("eval on the site a secret was typed on:\n%s", text)
	}
	e.must("tabs", map[string]any{"action": "new", "url": url("evil.test", "/e2e/login")})
	if text, isErr := e.call("eval", map[string]any{"expression": "location.hostname"}); !isErr || !strings.Contains(text, "SECRET_EVALUATE_BLOCKED") {
		t.Errorf("eval on a site a covered tab showed in a frame:\n%s", text)
	}
	e.must("session", map[string]any{"action": "create", "name": "other"})
	e.must("open", map[string]any{"url": url("evil.test", "/e2e/login"), "session": "other"})
	if text = e.must("eval", map[string]any{"expression": "location.hostname", "session": "other"}); !strings.Contains(text, "evil.test") {
		t.Errorf("eval:\n%s", text)
	}
	e.must("session", map[string]any{"action": "close", "name": "other"})
	e.must("events", map[string]any{"since": 0})
	text = e.must("session", map[string]any{"action": "list"})
	if !strings.Contains(text, "default") || !strings.Contains(text, "headless") {
		t.Errorf("session list:\n%s", text)
	}
	text = e.must("secret", map[string]any{"action": "list"})
	if !strings.Contains(text, "APP_PASS") || !strings.Contains(text, "EVIL_ONLY") {
		t.Errorf("secret list:\n%s", text)
	}
	if text, isErr := e.call("screenshot", map[string]any{}); isErr || !strings.Contains(text, `"format":"jpeg"`) {
		t.Errorf("screenshot:\n%s", text)
	}
	text = e.must("session", map[string]any{"action": "close"})
	if !strings.Contains(text, "ok") {
		t.Errorf("close:\n%s", text)
	}
}

func TestEndToEndBatchAndRefusals(t *testing.T) {
	e := startE2E(t, runtime.SourceVaultHost)
	if err := e.svc.HostSecrets().Grant(e.owner(), []runtime.HostSecret{
		{Name: "HOST_PASS", Value: hostPass, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}

	// Plain automation in one call: open, fill several fields, click, wait, snapshot.
	text := e.must("batch", map[string]any{"steps": []any{
		map[string]any{"tool": "open", "args": map[string]any{"url": url("app.test", "/e2e/login")}},
		map[string]any{"tool": "fill", "args": map[string]any{"fields": map[string]any{
			"input[name=email]": "bo@app.test", "input[name=password]": "<secret>HOST_PASS</secret>", "input[name=remember]": true}}},
		map[string]any{"tool": "click", "args": map[string]any{"target": "button[type=submit]"}},
		map[string]any{"tool": "wait", "args": map[string]any{"for": "text", "value": "Welcome bo@app.test"}},
		map[string]any{"tool": "snapshot", "args": map[string]any{}},
	}})
	if !strings.Contains(text, `"step":4`) || strings.Count(text, "snapshot ") != 1 {
		t.Fatalf("batch:\n%s", text)
	}
	if posts := e.posted.get("app.test"); len(posts) != 1 || posts[0]["password"] != hostPass {
		t.Fatalf("the host-supplied value did not reach the page")
	}

	// A batch that fills a secret, then navigates to another site and tries the same secret
	// there: the second fill is refused, nothing is typed, the batch stops.
	text, isErr := e.call("batch", map[string]any{"continue_on_error": true, "steps": []any{
		map[string]any{"tool": "open", "args": map[string]any{"url": url("app.test", "/e2e/login")}},
		map[string]any{"tool": "fill", "args": map[string]any{"target": "input[name=password]", "value": "<secret>APP_PASS</secret>"}},
		map[string]any{"tool": "open", "args": map[string]any{"url": url("evil.test", "/e2e/login")}},
		map[string]any{"tool": "fill", "args": map[string]any{"target": "input[name=password]", "value": "<secret>APP_PASS</secret>"}},
		map[string]any{"tool": "click", "args": map[string]any{"target": "button[type=submit]"}},
	}})
	if !isErr || !strings.Contains(text, "SECRET_DOMAIN_DENIED") || !strings.Contains(text, "APP_PASS") ||
		!strings.Contains(text, "input[name=password]") {
		t.Fatalf("refused batch:\n%s", text)
	}
	if strings.Contains(text, `"step":4`) {
		t.Errorf("the batch went on after a refused secret, although secrets always stop it:\n%s", text)
	}
	// The tab held the secret on app.test, so it stays covered on the other site: script is
	// refused there (what was typed is checked by the post below).
	if got, isErr := e.call("eval", map[string]any{"expression": "document.querySelector('input[name=password]').value.length"}); !isErr || !strings.Contains(got, "SECRET_EVALUATE_BLOCKED") {
		t.Errorf("eval in the covered tab on the other site:\n%s", got)
	}
	if posts := e.posted.get("evil.test"); len(posts) != 0 {
		t.Errorf("the other site received a post")
	}

	// Three fields where the second is refused: the first is typed, the third (a secret allowed
	// here) is not, and the error names the field and the secret.
	// In a session of its own: a secret was typed on app.test in this one, so eval stays refused
	// there, and the values are read with eval.
	e.must("session", map[string]any{"action": "create", "name": "three"})
	e.must("open", map[string]any{"url": url("app.test", "/e2e/three"), "session": "three"})
	snap := e.must("snapshot", map[string]any{"session": "three"})
	acct, partner, pw := ref(t, snap, "textbox", "Account"), ref(t, snap, "textbox", "Partner key"), ref(t, snap, "textbox", "Password")
	text, isErr = e.call("fill", map[string]any{"fields": map[string]any{acct: "acme", partner: "<secret>EVIL_ONLY</secret>", pw: "<secret>APP_PASS</secret>"}, "session": "three"})
	if !isErr || !strings.Contains(text, partner) || !strings.Contains(text, "EVIL_ONLY") {
		t.Fatalf("three fields:\n%s", text)
	}
	vals := e.must("eval", map[string]any{"expression": "['account','partner','pw'].map((id, i) => i ? document.getElementById(id).value.length : document.getElementById(id).value).join('|')", "session": "three"})
	if !strings.Contains(vals, "acme|0|0") {
		t.Errorf("field values after the refusal:\n%s", vals)
	}

	// A type action with a secret goes through the same checks.
	e.must("open", map[string]any{"url": url("evil.test", "/e2e/login")})
	text, isErr = e.call("act", map[string]any{"action": "type", "target": "input[name=password]", "text": "<secret>APP_PASS</secret>"})
	if !isErr || !strings.Contains(text, "SECRET_") {
		t.Errorf("type on another site:\n%s", text)
	}
}

func TestEndToEndSecretsOff(t *testing.T) {
	e := startE2E(t, runtime.SourceOff)
	e.must("open", map[string]any{"url": url("app.test", "/e2e/login")})
	text, isErr := e.call("fill", map[string]any{"target": "input[name=password]", "value": "<secret>APP_PASS</secret>"})
	if !isErr || !strings.Contains(text, "SECRETS_OFF") || !strings.Contains(text, "hint") {
		t.Errorf("fill with secrets off:\n%s", text)
	}
	text, isErr = e.call("secret", map[string]any{"action": "list"})
	if !isErr || !strings.Contains(text, "SECRETS_OFF") {
		t.Errorf("secret list with secrets off:\n%s", text)
	}
}
