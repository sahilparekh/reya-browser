package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// mcpPipe is an MCP client of serveMCPFront on pipes.
type mcpPipe struct {
	t     *testing.T
	in    io.WriteCloser
	mu    sync.Mutex
	reply map[string]chan []byte
	notes chan []byte
	done  chan int
}

func startMCPFront(t *testing.T, s mcpSetup) *mcpPipe {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &mcpPipe{t: t, in: inW, reply: map[string]chan []byte{}, notes: make(chan []byte, 1024), done: make(chan int, 1)}
	go func() {
		p.done <- serveMCPFront(context.Background(), s, inR, outW)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 1<<26)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.Unmarshal(line, &m)
			if m.Method != "" {
				select {
				case p.notes <- line:
				default:
				}
				continue
			}
			p.ch(string(m.ID)) <- line
		}
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return p
}

func (p *mcpPipe) ch(id string) chan []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reply[id] == nil {
		p.reply[id] = make(chan []byte, 1)
	}
	return p.reply[id]
}

func (p *mcpPipe) send(s string) {
	p.t.Helper()
	if _, err := io.WriteString(p.in, s+"\n"); err != nil {
		p.t.Fatal(err)
	}
}

func (p *mcpPipe) wait(id int, d time.Duration) []byte {
	p.t.Helper()
	select {
	case b := <-p.ch(fmt.Sprint(id)):
		return b
	case <-time.After(d):
		p.t.Fatalf("no answer to request %d within %s", id, d)
		return nil
	}
}

type mcpToolResult struct {
	Result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

func (p *mcpPipe) callTool(id int, name, args string, d time.Duration) (string, bool) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args))
	return decodeToolResult(p.t, p.wait(id, d))
}

func decodeToolResult(t *testing.T, b []byte) (string, bool) {
	t.Helper()
	var r mcpToolResult
	if err := json.Unmarshal(b, &r); err != nil || len(r.Result.Content) == 0 {
		t.Fatalf("not a tool result: %s", b)
	}
	return r.Result.Content[0].Text, r.Result.IsError
}

// mcp --service on the real service and a real browser: an MCP agent opens a page in a headless
// session and calls human wait; the session is the service's, listed for the operator with the
// MCP connection as its holder; the person takes it over in the dashboard's live view and hands it
// back, and the agent's call returns success. A second wait ends with `reya-browser session
// resume`. When the MCP client goes away, its session is closed.
func TestMCPServiceFrontEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	slow := time.Duration(1)
	if os.Getenv("CI") != "" {
		slow = 3
	}
	site := testsite.Start(t)
	site.HandleFunc("app.test", "GET /mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Front</title><h1>Served through the service</h1><button>Go</button>`)
	})

	daemonHome(t)
	_, cfg, dirs := reloadHome(t)
	lo := chrometest.Options(t, site)
	headless := true
	p := newInProc(t, func(s *daemonSetup) {
		s.Runtime = func(o *runtime.Options) {
			o.Launch, o.Headless, o.NoVault = lo, &headless, true
			o.Resolve = func(context.Context, string) (browser.Binary, error) {
				return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
			}
		}
	})
	var out, errb bytes.Buffer
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("start: %d\n%s\n%s\n%s", code, out.String(), errb.String(), p.logs.String())
	}
	t.Cleanup(func() { cmd("stop") })
	code, sout, serr := cmd("status", "--json")
	var rep struct {
		Health health
	}
	if code != 0 || json.Unmarshal([]byte(sout), &rep) != nil {
		t.Fatalf("status: %d %s %s", code, sout, serr)
	}
	base := ""
	for _, l := range rep.Health.Listeners {
		if l.Network == "tcp" {
			base = "http://" + l.Address
		}
	}
	paths := pathsFor(cfg, dirs)
	agentTok, opTok := readToken(t, paths.AgentTokenFile), readToken(t, paths.OperatorTokenFile)
	do := func(method, path, token, body string, jar http.CookieJar) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		hr, _ := http.NewRequest(method, base+path, rd)
		if token != "" {
			hr.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			hr.Header.Set("Content-Type", "application/json")
		}
		res, err := (&http.Client{Jar: jar, Timeout: 30 * time.Second}).Do(hr)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}

	var frontLog syncBuffer
	front := startMCPFront(t, mcpSetup{Config: cfg, Dirs: dirs,
		Log: slog.New(slog.NewTextHandler(&frontLog, &slog.HandlerOptions{Level: slog.LevelInfo}))})
	front.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e-agent","version":"1"}}}`)
	front.wait(1, 10*time.Second)

	// The tool list is the one the service serves its agents (the in-process server's list).
	front.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var listed struct {
		Result struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(front.wait(2, 10*time.Second), &listed); err != nil {
		t.Fatal(err)
	}
	st, body := do("GET", "/v1/tools", agentTok, "", nil)
	var served struct {
		Data struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"data"`
	}
	if st != 200 || json.Unmarshal(body, &served) != nil {
		t.Fatalf("GET /v1/tools: %d %s", st, body)
	}
	if !jsonEqual(listed.Result.Tools, served.Data.Tools) {
		t.Errorf("tools/list through the front differs from the service's tool list")
	}

	if text, isErr := front.callTool(30, "session", `{"action":"create","name":"mcpwork","headless":true}`, 90*time.Second*slow); isErr {
		t.Fatalf("session create: %s", text)
	}
	text, isErr := front.callTool(3, "open", `{"url":"https://app.test/mcp","session":"mcpwork"}`, 90*time.Second*slow)
	if isErr || !strings.HasPrefix(text, "ok · mcpwork/") || !strings.Contains(text, "Served through the service") {
		t.Fatalf("open: %s", text)
	}

	// The operator sees the session, held by this MCP connection, in the dashboard.
	st, body = do("POST", "/v1/dashboard/login", opTok, `{"session":"mcpwork"}`, nil)
	var link struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if st != 200 || json.Unmarshal(body, &link) != nil || link.Data.URL == "" {
		t.Fatalf("dashboard link: %d %s", st, body)
	}
	jar, _ := cookiejar.New(nil)
	if res, err := (&http.Client{Jar: jar}).Get(link.Data.URL); err != nil {
		t.Fatal(err)
	} else {
		res.Body.Close()
	}
	type view struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Headless bool   `json:"headless"`
		Lease    *struct {
			Owner string `json:"owner"`
		} `json:"lease"`
		Paused *struct {
			Kind string `json:"kind"`
		} `json:"paused"`
	}
	sessionView := func() view {
		t.Helper()
		st, body := do("GET", "/ui/api/sessions", "", "", jar)
		var l struct {
			Data struct {
				Sessions []view `json:"sessions"`
			} `json:"data"`
		}
		if st != 200 || json.Unmarshal(body, &l) != nil {
			t.Fatalf("dashboard sessions: %d %s", st, body)
		}
		for _, v := range l.Data.Sessions {
			if v.Name == "mcpwork" {
				return v
			}
		}
		t.Fatalf("the operator's session list does not show the MCP agent's session: %s", body)
		return view{}
	}
	v := sessionView()
	if !v.Headless || v.Lease == nil || !strings.HasPrefix(v.Lease.Owner, "api:mcp-e2e-agent:") {
		t.Fatalf("session as the operator sees it: %+v", v)
	}
	if code, sout, _ := cmd("status"); code != 0 || !strings.Contains(sout, "sessions        1") {
		t.Errorf("status: %d %s", code, sout)
	}

	// The agent asks a person and waits; progress comes through the front.
	front.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"human","arguments":{"action":"wait","session":"mcpwork","reason":"Take over, then hand back","timeout_ms":120000},"_meta":{"progressToken":"w4"}}}`)
	deadline := time.Now().Add(30 * time.Second * slow)
	for v = sessionView(); v.Paused == nil; v = sessionView() {
		if time.Now().After(deadline) {
			t.Fatal("the agent's wait did not pause the session")
		}
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case n := <-front.notes:
		if !strings.Contains(string(n), `"progressToken":"w4"`) || !strings.Contains(string(n), "waiting for a person to hand session mcpwork back") {
			t.Fatalf("progress: %s", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no progress came through the front during the wait")
	}
	// A headless session has no window to bring forward: takeover from the terminal says so.
	if code, _, serr := cmd("session", "takeover", "mcpwork"); code != 1 || !strings.Contains(serr, "SESSION_HEADLESS") {
		t.Errorf("session takeover of a headless session: %d %s", code, serr)
	}

	// The person takes over in the live view and hands back.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	u, _ := url.Parse(base + "/ui/")
	cookies := jar.Cookies(u)
	if len(cookies) != 1 {
		t.Fatalf("dashboard cookie: %v", cookies)
	}
	ws, _, err := wsock.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/ui/ws/sessions/"+v.ID+"/live",
		http.Header{"Origin": {base}, "Cookie": {cookies[0].Name + "=" + cookies[0].Value}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	next := func(what string, match func(map[string]any) bool) {
		t.Helper()
		_ = ws.SetReadDeadline(time.Now().Add(30 * time.Second * slow))
		for {
			typ, b, err := ws.ReadMessage()
			if err != nil {
				t.Fatalf("live view, waiting for %s: %v", what, err)
			}
			m := map[string]any{"t": "frame"}
			if typ == wsock.Text && json.Unmarshal(b, &m) != nil {
				t.Fatalf("live view message: %s", b)
			}
			if match(m) {
				return
			}
		}
	}
	sendWS := func(m map[string]any) {
		b, _ := json.Marshal(m)
		if err := ws.WriteMessage(wsock.Text, b); err != nil {
			t.Fatal(err)
		}
	}
	next("a frame of the headless session", func(m map[string]any) bool { return m["t"] == "frame" })
	sendWS(map[string]any{"t": "control", "action": "take"})
	next("control", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" && m["paused"] != nil })
	select {
	case b := <-front.ch("4"):
		t.Fatalf("the wait ended while the person held the session: %s", b)
	case <-time.After(500 * time.Millisecond):
	}
	sendWS(map[string]any{"t": "control", "action": "handback"})
	next("the hand-back", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] == nil })
	text, isErr = decodeToolResult(t, front.wait(4, 30*time.Second*slow))
	if isErr || !strings.HasPrefix(text, "ok") {
		t.Fatalf("human wait after the hand-back: %s", text)
	}
	ws.Close()

	// Again, ended with the operator command this time.
	front.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"human","arguments":{"action":"wait","session":"mcpwork","reason":"Check, then resume","timeout_ms":120000}}}`)
	deadline = time.Now().Add(30 * time.Second * slow)
	for v = sessionView(); v.Paused == nil; v = sessionView() {
		if time.Now().After(deadline) {
			t.Fatal("the second wait did not pause the session")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, sout, serr := cmd("session", "resume", "mcpwork"); code != 0 {
		t.Fatalf("session resume: %d %s %s", code, sout, serr)
	}
	text, isErr = decodeToolResult(t, front.wait(5, 30*time.Second*slow))
	if isErr || !strings.HasPrefix(text, "ok") {
		t.Fatalf("human wait after session resume: %s", text)
	}
	// The agent drives again.
	if text, isErr := front.callTool(6, "snapshot", `{"session":"mcpwork"}`, 60*time.Second*slow); isErr || !strings.Contains(text, "Served through the service") {
		t.Fatalf("snapshot after the hand-back: %s", text)
	}

	// The MCP client goes away: the front ends its client and the service closes the session.
	_ = front.in.Close()
	select {
	case code := <-front.done:
		if code != 0 {
			t.Fatalf("the front returned %d", code)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the front did not return after its input closed")
	}
	deadline = time.Now().Add(30 * time.Second * slow)
	for {
		st, body := do("GET", "/v1/health", opTok, "", nil)
		var h health
		if st == 200 && json.Unmarshal(body, &h) == nil && h.Sessions != nil && *h.Sessions == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the MCP connection's session was not closed when it ended: %s", body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, sout, serr := cmd("stop"); code != 0 {
		t.Fatalf("stop: %d %s %s", code, sout, serr)
	}
	for name, v := range map[string]string{"the agent token": agentTok, "the operator token": opTok} {
		if strings.Contains(frontLog.String(), v) {
			t.Errorf("%s reached the front's log", name)
		}
	}
	if strings.Contains(frontLog.String(), "Served through the service") {
		t.Errorf("the front logged page content:\n%s", frontLog.String())
	}
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}
