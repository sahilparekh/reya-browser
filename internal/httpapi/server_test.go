package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/session"
)

func TestNewRefusesBadTokens(t *testing.T) {
	reg := fakeRegistry(t)
	for _, c := range []struct{ a, o string }{
		{"", opTok}, {agentTok, ""}, {"short", opTok}, {agentTok, "short"}, {agentTok, agentTok},
	} {
		if _, err := New(Options{AgentToken: c.a, OperatorToken: c.o, Registry: reg}); err == nil {
			t.Errorf("tokens %q/%q accepted", c.a, c.o)
		}
	}
	if _, err := New(Options{AgentToken: agentTok, OperatorToken: opTok}); err == nil {
		t.Error("no registry accepted")
	}
	if _, err := New(Options{AgentToken: agentTok, OperatorToken: opTok, Registry: reg, Tools: "echo,nope"}); err == nil {
		t.Error("a tool filter naming an unknown tool was accepted")
	}
}

func TestToolCallEnvelopeAndText(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("tester")
	r := f.call(c, "echo", `{"text":"hi TOPSECRET"}`)
	if r.status != 200 || !r.env.OK || len(r.env.Notices) != 1 || !strings.Contains(string(r.env.Data), `"hi [secret:X]"`) {
		t.Fatalf("echo: %d %s", r.status, r.body)
	}
	if strings.Contains(r.body, "TOPSECRET") {
		t.Error("the renderer's masking was bypassed")
	}
	for _, h := range []string{"X-RB-API", "Cache-Control", "X-Content-Type-Options"} {
		if r.header.Get(h) == "" {
			t.Errorf("header %s missing", h)
		}
	}
	// The text form is the MCP text rendering.
	r = f.do(req{method: "POST", path: "/v1/echo?format=text", body: `{"text":"hi"}`, token: agentTok, client: c})
	if r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/plain") || !strings.Contains(r.body, "echo hi") ||
		!strings.Contains(r.body, "! nav: went somewhere") {
		t.Fatalf("text form: %d %q", r.status, r.body)
	}
	r = f.do(req{method: "POST", path: "/v1/echo", body: `{"text":"hi"}`, token: agentTok, client: c,
		header: map[string]string{"Accept": "text/plain"}})
	if !strings.HasPrefix(r.header.Get("Content-Type"), "text/plain") {
		t.Errorf("Accept: text/plain gave %s", r.header.Get("Content-Type"))
	}
	// No body means no arguments.
	r = f.do(req{method: "POST", path: "/v1/echo", token: agentTok, client: c})
	if r.status != 200 || !r.env.OK {
		t.Errorf("empty body: %d %s", r.status, r.body)
	}
	// Errors keep the envelope and get a fitting status.
	for _, c2 := range []struct {
		tool, args, code string
		status           int
	}{
		{"echo", `{"text":1}`, "INVALID_PARAMS", 400},
		{"echo", `{"nope":1}`, "INVALID_PARAMS", 400},
		{"echo", `not json`, "INVALID_PARAMS", 400},
		{"ech", `{}`, "UNKNOWN_TOOL", 404},
		{"boom", `{}`, "INTERNAL", 500},
	} {
		r := f.call(c, c2.tool, c2.args)
		if r.status != c2.status || r.code() != c2.code || r.env.OK || r.env.Error.Message == "" ||
			r.header.Get("X-Reya-Error") != c2.code {
			t.Errorf("%s %s: %d %s", c2.tool, c2.args, r.status, r.body)
		}
		if strings.Contains(r.body, "SECRETPANIC") || strings.Contains(r.body, "goroutine") {
			t.Errorf("%s leaked its panic: %s", c2.tool, r.body)
		}
	}
}

func TestToolFilter(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Tools = "echo,whoami" })
	c := f.client("")
	if r := f.call(c, "slow", `{}`); r.status != 403 || r.code() != "TOOL_DISABLED" {
		t.Errorf("filtered tool: %d %s", r.status, r.body)
	}
	r := f.do(req{method: "GET", path: "/v1/tools", token: agentTok})
	if r.status != 200 || !strings.Contains(string(r.env.Data), `"echo"`) || strings.Contains(string(r.env.Data), `"slow"`) {
		t.Errorf("tools: %s", r.body)
	}
}

func TestPanicsAreContained(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("")
	r := f.call(c, "badrender", `{}`)
	if r.status != 500 || r.code() != "INTERNAL" || strings.Contains(r.body, "goroutine") || strings.Contains(r.body, "exploded") {
		t.Fatalf("panicking renderer: %d %s", r.status, r.body)
	}
	if !strings.Contains(r.env.Error.Message, "ref ") {
		t.Errorf("no reference in %q", r.env.Error.Message)
	}
	// The server keeps serving.
	if r := f.call(c, "echo", `{}`); r.status != 200 {
		t.Errorf("after a panic: %d", r.status)
	}
}

func TestAuthentication(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.OnShutdown = func() {} })
	c := f.client("")
	routes := []req{
		{method: "GET", path: "/health"}, {method: "GET", path: "/v1/health"}, {method: "GET", path: "/v1/version"},
		{method: "GET", path: "/v1/tools"}, {method: "POST", path: "/v1/clients"}, {method: "POST", path: "/v1/echo", body: `{}`},
		{method: "GET", path: "/v1/sessions"}, {method: "PUT", path: "/v1/sessions/a/secrets", body: `[]`},
		{method: "DELETE", path: "/v1/sessions/a"}, {method: "GET", path: "/v1/events?session=a"},
		{method: "POST", path: "/v1/admin/shutdown"}, {method: "GET", path: "/nope"}, {method: "PATCH", path: "/v1/echo"},
	}
	for _, q := range routes {
		for name, mod := range map[string]func(*http.Request){
			"no token":     func(*http.Request) {},
			"wrong token":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+agentTok+"x") },
			"basic scheme": func(r *http.Request) { r.Header.Set("Authorization", "Basic "+agentTok) },
			"two headers": func(r *http.Request) {
				r.Header.Add("Authorization", "Bearer "+agentTok)
				r.Header.Add("Authorization", "Bearer "+agentTok)
			},
			"cookie": func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "rb_session", Value: agentTok}) },
			"query":  func(r *http.Request) { r.URL.RawQuery = "token=" + agentTok + "&access_token=" + agentTok },
		} {
			var body io.Reader
			if q.body != "" {
				body = strings.NewReader(q.body)
			}
			hr, _ := http.NewRequest(q.method, f.ts.URL+q.path, body)
			hr.Header.Set("Content-Type", "application/json")
			hr.Header.Set(ClientHeader, c)
			mod(hr)
			res, err := f.ts.Client().Do(hr)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 401 || !strings.Contains(string(b), `"UNAUTHORIZED"`) || res.Header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s %s with %s: %d %s", q.method, q.path, name, res.StatusCode, b)
			}
		}
	}
	// Health answers either token, with the identity a client checks before trusting the service.
	for _, tok := range []string{agentTok, opTok} {
		r := f.do(req{method: "GET", path: "/health", token: tok})
		if r.status != 200 || !strings.Contains(r.body, `"service":"reya-browser"`) || !strings.Contains(r.body, `"pid"`) {
			t.Errorf("health: %d %s", r.status, r.body)
		}
	}
	if r := f.do(req{method: "GET", path: "/v1/version", token: opTok}); r.status != 200 || !strings.Contains(r.body, `"api":1`) {
		t.Errorf("version: %d %s", r.status, r.body)
	}
}

func TestTokenClasses(t *testing.T) {
	stopped := make(chan struct{}, 1)
	f := newFixture(t, func(o *Options) { o.OnShutdown = func() { stopped <- struct{}{} } })
	c := f.client("")
	// The agent token never reaches an operator route.
	for _, q := range []req{
		{method: "PUT", path: "/v1/sessions/a/secrets", body: `[{"name":"X","value":"abcdefgh","domains":["a.test"]}]`},
		{method: "DELETE", path: "/v1/sessions/a/secrets"},
		{method: "POST", path: "/v1/admin/shutdown"},
		{method: "DELETE", path: "/v1/sessions/a?force=true"},
	} {
		q.token, q.client = agentTok, c
		r := f.do(q)
		if r.status != 403 || r.code() != "OPERATOR_ONLY" {
			t.Errorf("agent token on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	// The operator token does not make tool calls.
	for _, q := range []req{
		{method: "POST", path: "/v1/echo", body: `{}`}, {method: "GET", path: "/v1/tools"},
		{method: "POST", path: "/v1/clients"}, {method: "GET", path: "/v1/sessions"},
	} {
		q.token, q.client = opTok, c
		r := f.do(q)
		if r.status != 403 || r.code() != "AGENT_ONLY" {
			t.Errorf("operator token on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	if r := f.do(req{method: "POST", path: "/v1/admin/shutdown", token: opTok}); r.status != 200 || !r.env.OK {
		t.Fatalf("shutdown: %d %s", r.status, r.body)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Error("the shutdown hook did not run")
	}
}

func TestHostOriginAndFetchMetadata(t *testing.T) {
	f := newFixture(t, func(o *Options) {
		o.AllowedHosts = []string{"reya.internal", "box.lan:9333"}
		o.AllowedOrigins = []string{"http://127.0.0.1:9333"}
	})
	c := f.client("")
	ok := func(q req) resp {
		q.method, q.path, q.body, q.token, q.client = "POST", "/v1/echo", `{}`, agentTok, c
		return f.do(q)
	}
	for _, h := range []string{"evil.test", "evil.test:9333", "127.0.0.1.evil.test", "localhost.evil.test:80", "box.lan:80",
		"10.0.0.1:9333", "0.0.0.0:9333", "[fe80::1]:9333"} {
		r := ok(req{host: h})
		if r.status != 403 || r.code() != "FORBIDDEN_ORIGIN" {
			t.Errorf("Host %q: %d %s", h, r.status, r.body)
		}
		noCORS(t, r)
	}
	for _, h := range []string{"localhost", "LOCALHOST:9333", "localhost.:1", "127.0.0.1", "127.0.0.2:80", "[::1]:9333",
		"reya.internal:1234", "box.lan:9333"} {
		if r := ok(req{host: h}); r.status != 200 {
			t.Errorf("Host %q refused: %d %s", h, r.status, r.body)
		}
	}
	// A request from a web page carries an Origin, or at least Sec-Fetch-Site.
	for name, hdr := range map[string]map[string]string{
		"foreign origin":   {"Origin": "http://evil.test"},
		"null origin":      {"Origin": "null"},
		"loopback origin":  {"Origin": "http://localhost:8080"},
		"cross-site fetch": {"Sec-Fetch-Site": "cross-site"},
		"same-site fetch":  {"Sec-Fetch-Site": "same-site"},
	} {
		r := ok(req{header: hdr})
		if r.status != 403 || r.code() != "FORBIDDEN_ORIGIN" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
		noCORS(t, r)
	}
	if r := ok(req{header: map[string]string{"Origin": "http://127.0.0.1:9333", "Sec-Fetch-Site": "same-origin"}}); r.status != 200 {
		t.Errorf("allowed origin refused: %d %s", r.status, r.body)
	}
	if r := ok(req{header: map[string]string{"Sec-Fetch-Site": "none"}}); r.status != 200 {
		t.Errorf("a typed-in request refused: %d", r.status)
	}
	// A CORS preflight is refused and answered without CORS headers.
	r := f.do(req{method: "OPTIONS", path: "/v1/echo", header: map[string]string{"Origin": "http://evil.test",
		"Access-Control-Request-Method": "POST"}})
	if r.status != 403 {
		t.Errorf("preflight: %d", r.status)
	}
	noCORS(t, r)
}

func TestBodiesAndMethods(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxBodyBytes = 1024 })
	c := f.client("")
	big := `{"text":"` + strings.Repeat("a", 2000) + `"}`
	if r := f.call(c, "echo", big); r.status != 413 || r.code() != "BODY_TOO_LARGE" {
		t.Errorf("oversized: %d %s", r.status, r.body)
	}
	// Without a length the limit holds while reading.
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, big)
		_ = pw.Close()
	}()
	hr, _ := http.NewRequest("POST", f.ts.URL+"/v1/echo", pr)
	hr.Header.Set("Authorization", "Bearer "+agentTok)
	hr.Header.Set(ClientHeader, c)
	hr.Header.Set("Content-Type", "application/json")
	res, err := f.ts.Client().Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 413 || !strings.Contains(string(b), "BODY_TOO_LARGE") {
		t.Errorf("chunked oversized: %d %s", res.StatusCode, b)
	}
	// Bodies must be JSON.
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", "application/jsonx"} {
		r := f.do(req{method: "POST", path: "/v1/echo", body: `{}`, ctype: ct, token: agentTok, client: c})
		if r.status != 415 || r.code() != "UNSUPPORTED_MEDIA_TYPE" {
			t.Errorf("Content-Type %q: %d %s", ct, r.status, r.body)
		}
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", body: `{}`, ctype: "application/json; charset=utf-8", token: agentTok, client: c}); r.status != 200 {
		t.Errorf("JSON with charset: %d %s", r.status, r.body)
	}
	hr, _ = http.NewRequest("POST", f.ts.URL+"/v1/echo", strings.NewReader(`{}`))
	hr.Header.Set("Authorization", "Bearer "+agentTok)
	hr.Header.Set(ClientHeader, c)
	res, err = f.ts.Client().Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 415 {
		t.Errorf("a body without Content-Type: %d", res.StatusCode)
	}
	// Methods.
	for _, q := range []struct{ method, path, allow string }{
		{"GET", "/v1/echo", "POST"}, {"PUT", "/v1/echo", "POST"}, {"DELETE", "/v1/clients", "POST"},
		{"POST", "/v1/health", "GET, HEAD"}, {"GET", "/v1/sessions/a/secrets", "DELETE, PUT"}, {"PUT", "/v1/sessions", "GET, POST"},
	} {
		r := f.do(req{method: q.method, path: q.path, token: agentTok, client: c})
		if r.status != 405 || r.code() != "METHOD_NOT_ALLOWED" || r.header.Get("Allow") != q.allow {
			t.Errorf("%s %s: %d %q %s", q.method, q.path, r.status, r.header.Get("Allow"), r.body)
		}
	}
	if r := f.do(req{method: "GET", path: "/v2/x", token: agentTok}); r.status != 404 || r.code() != "ROUTE_NOT_FOUND" {
		t.Errorf("unknown route: %d %s", r.status, r.body)
	}
}

func TestClientsAndCallerIdentity(t *testing.T) {
	f := newFixture(t, nil)
	if r := f.do(req{method: "POST", path: "/v1/echo", body: `{}`, token: agentTok}); r.status != 400 || r.code() != "CLIENT_REQUIRED" {
		t.Errorf("no client: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", body: `{}`, token: agentTok, client: "c_nope"}); r.status != 404 || r.code() != "CLIENT_UNKNOWN" {
		t.Errorf("unknown client: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/clients", body: `{"name":"x","extra":1}`, token: agentTok}); r.status != 400 {
		t.Errorf("handshake with unknown fields: %d", r.status)
	}
	a, b := f.client("agent:a\tb"), f.client("")
	who := func(c string) map[string]any {
		r := f.call(c, "whoami", `{}`)
		var d map[string]any
		if err := json.Unmarshal(r.env.Data, &d); err != nil {
			t.Fatalf("whoami: %s", r.body)
		}
		return d
	}
	wa, wa2, wb := who(a), who(a), who(b)
	if wa["owner"] != wa2["owner"] || wa["owner"] != wa["ctx"] || wa["conn"] != true {
		t.Errorf("one client is not one caller: %v %v", wa, wa2)
	}
	if wa["owner"] == wb["owner"] {
		t.Errorf("two clients share a caller: %v", wa["owner"])
	}
	if o, _ := wa["owner"].(string); !strings.HasPrefix(o, "api:agent-a-b:") {
		t.Errorf("owner %q", o)
	}
	if r := f.do(req{method: "POST", path: "/v1/clients/" + a + "/ping", token: agentTok}); r.status != 200 {
		t.Errorf("ping: %d %s", r.status, r.body)
	}
	// Ending a client closes what it holds, once.
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + a, token: agentTok}); r.status != 200 {
		t.Fatalf("end: %d %s", r.status, r.body)
	}
	ended := f.endedCallers()
	if len(ended) != 1 || ended[0].Owner != wa["owner"] || ended[0].Conn == nil || ended[0].Conn.Alive() {
		t.Fatalf("ended: %+v", ended)
	}
	if r := f.call(a, "echo", `{}`); r.code() != "CLIENT_UNKNOWN" {
		t.Errorf("an ended client still calls: %s", r.body)
	}
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + a, token: agentTok}); r.status != 404 {
		t.Errorf("second end: %d", r.status)
	}
}

func TestClientsExpire(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.ClientIdle = 150 * time.Millisecond })
	idle, busy := f.client("idle"), f.client("busy")
	// A client with a call running does not expire, however long the call takes.
	done := make(chan resp, 1)
	go func() { done <- f.call(busy, "slow", `{"ms":600}`) }()
	eventually(t, 3*time.Second, "the idle client to expire", func() bool { return len(f.endedCallers()) == 1 })
	if r := f.call(idle, "echo", `{}`); r.code() != "CLIENT_UNKNOWN" {
		t.Errorf("an expired client still calls: %s", r.body)
	}
	if r := <-done; r.status != 200 || !r.env.OK {
		t.Errorf("the busy client's call: %d %s", r.status, r.body)
	}
	if r := f.call(busy, "echo", `{}`); r.status != 200 {
		t.Errorf("the busy client expired during its call: %s", r.body)
	}
	eventually(t, 3*time.Second, "the busy client to expire after its call", func() bool { return len(f.endedCallers()) == 2 })
}

func TestClientLimit(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxClients = 2 })
	f.client("")
	f.client("")
	if r := f.do(req{method: "POST", path: "/v1/clients", token: agentTok}); r.status != 429 || r.code() != "API_BUSY" {
		t.Errorf("third client: %d %s", r.status, r.body)
	}
}

func TestDisconnectCancelsTheCall(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := f.send(req{method: "POST", path: "/v1/slow", body: `{"ms":60000,"tag":"disconnect"}`, token: agentTok, client: c, ctx: ctx})
		errc <- err
	}()
	waitTag(t, slowStarted, "disconnect")
	cancel()
	waitTag(t, slowEnded, "disconnect")
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("client error: %v", err)
	}
	eventually(t, 2*time.Second, "the call to be counted out", func() bool {
		f.srv.mu.Lock()
		defer f.srv.mu.Unlock()
		return f.srv.calls == 0
	})
	eventually(t, 2*time.Second, "the log to show the abandoned call", func() bool {
		return strings.Contains(f.logs.String(), "status=499")
	})
}

func TestEndingAClientCancelsItsCalls(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("")
	done := make(chan resp, 1)
	go func() { done <- f.call(c, "slow", `{"ms":60000,"tag":"end-client"}`) }()
	waitTag(t, slowStarted, "end-client")
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + c, token: agentTok}); r.status != 200 {
		t.Fatalf("end: %d %s", r.status, r.body)
	}
	waitTag(t, slowEnded, "end-client")
	// The caller is still there: it learns its client was ended elsewhere.
	if r := <-done; r.code() != "CANCELLED" || r.status != 409 {
		t.Errorf("the call of an ended client: %d %s", r.status, r.body)
	}
	if len(f.endedCallers()) != 1 {
		t.Error("the client's leftovers were not closed")
	}
}

func TestCallTimeLimit(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxCallDuration = 100 * time.Millisecond })
	c := f.client("")
	r := f.call(c, "slow", `{"ms":60000}`)
	if r.status != 408 || r.code() != "TIMEOUT" {
		t.Errorf("over the limit: %d %s", r.status, r.body)
	}
}

func TestInFlightLimit(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxInFlight = 1 })
	c := f.client("")
	done := make(chan resp, 1)
	go func() { done <- f.call(c, "slow", `{"ms":60000,"tag":"limit"}`) }()
	waitTag(t, slowStarted, "limit")
	if r := f.call(c, "echo", `{}`); r.status != 429 || r.code() != "API_BUSY" {
		t.Errorf("second call: %d %s", r.status, r.body)
	}
	f.do(req{method: "DELETE", path: "/v1/clients/" + c, token: agentTok})
	<-done
	waitTag(t, slowEnded, "limit")
}

func TestShutdownDrains(t *testing.T) {
	f := newFixture(t, nil)
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- f.srv.Serve(l) }()
	base := "http://" + l.Addr().String()
	c := f.client("")
	call := func(path, body string) (int, string) {
		hr, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
		hr.Header.Set("Authorization", "Bearer "+agentTok)
		hr.Header.Set(ClientHeader, c)
		hr.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(hr)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	done := make(chan string, 1)
	go func() {
		st, b := call("/v1/slow", `{"ms":400,"tag":"drain"}`)
		done <- fmt.Sprint(st, " ", b)
	}()
	waitTag(t, slowStarted, "drain")
	shut := make(chan error, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shut <- f.srv.Shutdown(ctx)
	}()
	eventually(t, 2*time.Second, "draining", f.srv.isDraining)
	if st, b := call("/v1/echo", `{}`); st != 503 || !strings.Contains(b, "SERVICE_UNAVAILABLE") {
		// The listener may already be closed, which refuses the call too.
		if st != 0 {
			t.Errorf("a call during the drain: %d %s", st, b)
		}
	}
	if got := <-done; !strings.HasPrefix(got, "200 ") || !strings.Contains(got, `"ok":true`) {
		t.Errorf("the running call: %s", got)
	}
	if err := <-shut; err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Error("shutdown did not wait for the running call")
	}
	if err := <-served; err != nil {
		t.Errorf("serve: %v", err)
	}
}

func TestShutdownCancelsAfterItsDeadline(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("")
	done := make(chan resp, 1)
	go func() { done <- f.call(c, "slow", `{"ms":600000,"tag":"forced"}`) }()
	waitTag(t, slowStarted, "forced")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("shutdown: %v", err)
	}
	waitTag(t, slowEnded, "forced")
	// The caller should retry later, not think it gave up itself.
	if r := <-done; r.code() != "SERVICE_UNAVAILABLE" || r.status != 503 {
		t.Errorf("the cancelled call: %d %s", r.status, r.body)
	}
}

func TestConcurrentClients(t *testing.T) {
	f := newFixture(t, nil)
	var wg sync.WaitGroup
	errs := make(chan string, 400)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := f.client(fmt.Sprintf("agent%d", i))
			var owner string
			for j := 0; j < 12; j++ {
				r := f.call(c, "whoami", `{}`)
				var d map[string]any
				_ = json.Unmarshal(r.env.Data, &d)
				o, _ := d["owner"].(string)
				if owner == "" {
					owner = o
				}
				if o == "" || o != owner || !strings.HasPrefix(o, fmt.Sprintf("api:agent%d:", i)) {
					errs <- fmt.Sprintf("client %d call %d: %s", i, j, r.body)
				}
				if r := f.call(c, "echo", fmt.Sprintf(`{"text":"%d-%d"}`, i, j)); !strings.Contains(string(r.env.Data), fmt.Sprintf(`"%d-%d"`, i, j)) {
					errs <- "echo: " + r.body
				}
			}
			if j := f.do(req{method: "DELETE", path: "/v1/clients/" + c, token: agentTok}); j.status != 200 {
				errs <- "end: " + j.body
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if n := len(f.endedCallers()); n != 16 {
		t.Errorf("%d clients ended", n)
	}
}

func TestOperatorClose(t *testing.T) {
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "a"}}}
	f := newFixture(t, func(o *Options) { o.Sessions = fs })
	r := f.do(req{method: "DELETE", path: "/v1/sessions/a?force=true", token: opTok})
	if r.status != 200 || !r.env.OK || r.env.Session != "a" {
		t.Fatalf("operator close: %d %s", r.status, r.body)
	}
	if got := fs.closed(); len(got) != 1 || got[0] != "a/force=true/human=true" {
		t.Errorf("closed: %v", got)
	}
	if r := f.do(req{method: "DELETE", path: "/v1/sessions/a?force=maybe", token: opTok}); r.status != 400 {
		t.Errorf("bad force: %d", r.status)
	}
	if r := f.do(req{method: "DELETE", path: "/v1/sessions/zz", token: opTok}); r.status != 404 || r.code() != "SESSION_NOT_FOUND" {
		t.Errorf("unknown session: %d %s", r.status, r.body)
	}
}

func waitTag(t *testing.T, ch chan string, tag string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == tag {
				return
			}
		case <-timeout:
			t.Fatalf("no %q", tag)
		}
	}
}

// TestKeepAliveDeadlines checks that the write deadline of one answer does not cut short a
// later, longer call on the same connection.
func TestKeepAliveDeadlines(t *testing.T) {
	old := writeTimeout
	writeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { writeTimeout = old })
	f := newFixture(t, nil)
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.srv.Serve(l) }()
	c := f.client("")
	hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	defer hc.CloseIdleConnections()
	var conns []string
	for _, body := range []string{`{"ms":0}`, `{"ms":400}`} {
		hr, _ := http.NewRequest("POST", "http://"+l.Addr().String()+"/v1/slow", strings.NewReader(body))
		hr.Header.Set("Authorization", "Bearer "+agentTok)
		hr.Header.Set(ClientHeader, c)
		hr.Header.Set("Content-Type", "application/json")
		hr = hr.WithContext(httptraceConn(hr.Context(), &conns))
		res, err := hc.Do(hr)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(b), `"ok":true`) {
			t.Fatalf("%s: %d %s", body, res.StatusCode, b)
		}
	}
	if len(conns) != 2 || conns[0] != conns[1] {
		t.Skipf("the two calls did not share a connection: %v", conns)
	}
}
