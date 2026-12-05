package httpapi

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// rawDo sends a request without following redirects and without the fixture's defaults.
func rawDo(t *testing.T, f *fixture, method, path, token string, hdr map[string]string, body io.Reader) (int, http.Header, string) {
	t.Helper()
	hr, err := http.NewRequest(method, f.ts.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		hr.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		hr.Header.Set(k, v)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(hr)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

// rawHTTP writes a request line by line on a TCP connection and returns the status line.
func rawHTTP(t *testing.T, f *fixture, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(f.ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line)
}

// Paths that look like an operator route, or try to reach one through path tricks or method
// override headers, never run it with the agent token or without a token.
func TestReviewRouteQuirksKeepTokenClasses(t *testing.T) {
	var stopped atomic.Int32
	f := newFixture(t, func(o *Options) { o.OnShutdown = func() { stopped.Add(1) } })
	for _, q := range []struct{ method, path, token string }{
		{"POST", "/v1/admin/shutdown", agentTok},
		{"POST", "/v1/admin/shutdown", ""},
		{"POST", "/v1/admin/shutdown/", opTok},
		{"POST", "/v1/admin%2Fshutdown", agentTok},
		{"POST", "/v1/admin%2fshutdown", opTok},
		{"POST", "/V1/admin/shutdown", agentTok},
		{"POST", "/v1/ADMIN/shutdown", agentTok},
		{"POST", "/v1//admin/shutdown", agentTok},
		{"POST", "/v1/x/../admin/shutdown", agentTok},
		{"POST", "/v1/admin/./shutdown", ""},
		{"GET", "/v1/admin/shutdown", opTok},
		{"HEAD", "/v1/admin/shutdown", opTok},
		{"OPTIONS", "/v1/admin/shutdown", ""},
	} {
		st, h, body := rawDo(t, f, q.method, q.path, q.token, map[string]string{
			"X-HTTP-Method-Override": "POST", "X-Method-Override": "POST", "Content-Type": "application/json"}, nil)
		if st == 200 {
			t.Errorf("%s %s (token %v): 200 %s", q.method, q.path, q.token != "", body)
		}
		for k := range h {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("%s %s: CORS header %s", q.method, q.path, k)
			}
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := stopped.Load(); n != 0 {
		t.Fatalf("shutdown ran %d times through a quirky path", n)
	}
	// The real route with the operator token works, so the checks above are meaningful.
	if st, _, body := rawDo(t, f, "POST", "/v1/admin/shutdown", opTok, nil, nil); st != 200 {
		t.Fatalf("operator shutdown: %d %s", st, body)
	}
	eventually(t, 2*time.Second, "shutdown hook", func() bool { return stopped.Load() == 1 })

	// Secrets: method override headers and path tricks do not turn the agent token into an operator.
	f2 := newFixture(t, func(o *Options) {
		o.Sessions = &fakeSessions{list: []session.Info{{ID: "s_a", Name: "a"}}}
		h := hostService(t, runtime.SourceHost, nil).HostSecrets()
		h.Open("s_a", "a")
		o.Secrets = h
	})
	for _, q := range []struct{ method, path string }{
		{"PUT", "/v1/sessions/a/secrets"},
		{"POST", "/v1/sessions/a/secrets"},
		{"PUT", "/v1/sessions/a/secrets/"},
		{"PUT", "/v1/sessions/a%2Fsecrets"},
		{"PUT", "/v1/sessions//a/secrets"},
		{"DELETE", "/v1/sessions/a/secrets"},
	} {
		st, _, body := rawDo(t, f2, q.method, q.path, agentTok, map[string]string{
			"X-HTTP-Method-Override": "PUT", "Content-Type": "application/json"},
			strings.NewReader(`[{"name":"P1","value":"`+handedValue+`","domains":["a.test"]}]`))
		if st == 200 {
			t.Errorf("agent %s %s: 200 %s", q.method, q.path, body)
		}
		if strings.Contains(body, handedValue) {
			t.Errorf("agent %s %s: value echoed", q.method, q.path)
		}
	}
	// The operator token does not run tools, under any spelling of the tool route.
	for _, p := range []string{"/v1/echo", "/v1/events", "/v1/sessions", "/v1/%65cho"} {
		st, _, body := rawDo(t, f2, "POST", p, opTok, map[string]string{"Content-Type": "application/json", ClientHeader: "c_x"},
			strings.NewReader(`{}`))
		if st != 403 {
			t.Errorf("operator POST %s: %d %s", p, st, body)
		}
	}
}

// Host header parsing: loopback names in every spelling pass; look-alikes and other names fail.
func TestReviewHostVariants(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.AllowedHosts = []string{"svc.internal", "Box.Local:9000"} })
	for host, ok := range map[string]bool{
		"127.0.0.1":                true,
		"127.0.0.1:1":              true,
		"LOCALHOST":                true,
		"localhost.":               true,
		"localhost.:80":            true,
		"[::1]":                    true,
		"[::1]:9333":               true,
		"[::ffff:127.0.0.1]:1":     true,
		"svc.internal:1234":        true,
		"SVC.INTERNAL":             true,
		"box.local:9000":           true,
		"box.local:9001":           false,
		"box.local":                false,
		"localhost.evil.test":      false,
		"localhost.evil.test:80":   false,
		"evil.localhost":           false,
		"127.0.0.1.nip.io":         false,
		"0.0.0.0":                  false,
		"10.0.0.1":                 false,
		"[::]:80":                  false,
		"svc.internal.evil.test":   false,
		"evil.test":                false,
		"[fe80::1]:80":             false,
		"192.168.0.1:80":           false,
		"localhost.evil.test.:443": false,
	} {
		r := f.do(req{method: "GET", path: "/v1/health", token: agentTok, host: host})
		if got := r.status == 200; got != ok {
			t.Errorf("Host %q: %d %s", host, r.status, r.body)
		}
		noCORS(t, r)
	}
	// An absolute-form target names the host that counts, whatever the Host header says.
	if st := rawHTTP(t, f, "GET http://evil.test/v1/health HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+agentTok+"\r\nConnection: close\r\n\r\n"); !strings.Contains(st, " 403 ") {
		t.Errorf("absolute-form target to a foreign host: %s", st)
	}
	if st := rawHTTP(t, f, "GET /v1/health HTTP/1.0\r\nAuthorization: Bearer "+agentTok+"\r\n\r\n"); !strings.Contains(st, " 403 ") {
		t.Errorf("HTTP/1.0 without Host: %s", st)
	}
	if st := rawHTTP(t, f, "GET /v1/health HTTP/1.1\r\nHost: localhost.evil.test\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+agentTok+"\r\nConnection: close\r\n\r\n"); strings.Contains(st, " 200 ") {
		t.Errorf("duplicate Host headers: %s", st)
	}
}

// Browser-made requests are refused before anything else, with no CORS headers, whatever the
// token or route.
func TestReviewOriginAndFetchMetadata(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.AllowedOrigins = []string{"http://127.0.0.1:9333"} })
	c := f.client("")
	for _, h := range []map[string]string{
		{"Origin": "null"},
		{"Origin": ""},
		{"Origin": "HTTP://127.0.0.1:9333"},
		{"Origin": "http://127.0.0.1:9333/"},
		{"Origin": "http://localhost:9333"},
		{"Sec-Fetch-Site": "same-origin"},
		{"Sec-Fetch-Site": "same-site"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "CROSS-SITE"},
	} {
		for _, p := range []string{"/v1/echo", "/v1/health", "/nope", "/v1/admin/shutdown"} {
			r := f.do(req{method: "POST", path: p, body: `{"text":"x"}`, token: agentTok, client: c, header: h})
			if r.status != 403 || r.code() != "FORBIDDEN_ORIGIN" {
				t.Errorf("%v on %s: %d %s", h, p, r.status, r.body)
			}
			noCORS(t, r)
		}
	}
	if st := rawHTTP(t, f, "POST /v1/echo HTTP/1.1\r\nHost: 127.0.0.1\r\nOrigin: http://127.0.0.1:9333\r\nOrigin: http://evil.test\r\n"+
		"Authorization: Bearer "+agentTok+"\r\nX-Reya-Client: "+c+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"); !strings.Contains(st, " 403 ") {
		t.Errorf("two Origin headers: %s", st)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", body: `{}`, token: agentTok, client: c,
		header: map[string]string{"Origin": "http://127.0.0.1:9333", "Sec-Fetch-Site": "cross-site"}}); r.status != 200 {
		t.Errorf("allowed origin: %d %s", r.status, r.body)
	}
	// A text/plain body (a request a page can send without a preflight) never runs a tool.
	for _, ct := range []string{"text/plain", "text/plain; charset=utf-8", "application/x-www-form-urlencoded",
		"multipart/form-data; boundary=x", "application/jsonx", "application/json-patch+json", "application/json, text/plain"} {
		r := f.do(req{method: "POST", path: "/v1/echo", body: `{"text":"x"}`, ctype: ct, token: agentTok, client: c})
		if r.status != 415 {
			t.Errorf("Content-Type %q: %d %s", ct, r.status, r.body)
		}
	}
	for _, ct := range []string{"APPLICATION/JSON", "application/json; charset=utf-8", "application/json;charset=UTF-8"} {
		r := f.do(req{method: "POST", path: "/v1/echo", body: `{"text":"x"}`, ctype: ct, token: agentTok, client: c})
		if r.status != 200 {
			t.Errorf("Content-Type %q: %d %s", ct, r.status, r.body)
		}
	}
}

// Token parsing: only one Authorization header with a Bearer token of the right class passes.
func TestReviewTokenParsing(t *testing.T) {
	f := newFixture(t, nil)
	for _, h := range []string{
		"Bearer " + agentTok + "x",
		"Bearer " + agentTok[:len(agentTok)-1],
		"Basic " + agentTok,
		"Bearer",
		"Bearer ",
		agentTok,
		"Bearer\t" + agentTok,
		"Bearer " + strings.ToUpper(agentTok),
	} {
		st, _, body := rawDo(t, f, "GET", "/v1/version", "", map[string]string{"Authorization": h}, nil)
		if st != 401 {
			t.Errorf("Authorization %q: %d %s", h, st, body)
		}
	}
	for _, h := range []string{"bearer " + agentTok, "BEARER  " + agentTok + " "} {
		if st, _, body := rawDo(t, f, "GET", "/v1/version", "", map[string]string{"Authorization": h}, nil); st != 200 {
			t.Errorf("Authorization %q: %d %s", h, st, body)
		}
	}
	// Two Authorization headers are refused even if one is valid.
	if st := rawHTTP(t, f, "GET /v1/version HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+agentTok+
		"\r\nAuthorization: Bearer "+opTok+"\r\nConnection: close\r\n\r\n"); !strings.Contains(st, " 401 ") {
		t.Errorf("two Authorization headers: %s", st)
	}
	// Tokens that are equal, short or empty are refused at construction.
	for _, p := range [][2]string{{agentTok, agentTok}, {"", opTok}, {agentTok, ""}, {"short", opTok}} {
		if _, err := New(Options{AgentToken: p[0], OperatorToken: p[1], Registry: fakeRegistry(t)}); err == nil {
			t.Errorf("tokens %q/%q accepted", p[0], p[1])
		}
	}
}

// Client ids: an ended client's id is refused, and an id of the right shape that was never
// issued is unknown.
func TestReviewClientIDs(t *testing.T) {
	f := newFixture(t, nil)
	a := f.client("a")
	if r := f.call(a, "echo", `{}`); r.status != 200 {
		t.Fatalf("call: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + a, token: agentTok}); r.status != 200 {
		t.Fatalf("end: %d %s", r.status, r.body)
	}
	for _, id := range []string{a, a + " ", strings.ToUpper(a), "c_" + strings.Repeat("0", 32), "c_", a[:len(a)-1]} {
		if r := f.call(id, "echo", `{}`); r.status != 404 || r.code() != "CLIENT_UNKNOWN" {
			t.Errorf("id %q: %d %s", id, r.status, r.body)
		}
	}
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + a, token: agentTok}); r.status != 404 {
		t.Errorf("ending twice: %d", r.status)
	}
	// The operator token cannot start, ping or end clients.
	b := f.client("b")
	for _, q := range []req{
		{method: "POST", path: "/v1/clients", token: opTok},
		{method: "POST", path: "/v1/clients/" + b + "/ping", token: opTok},
		{method: "DELETE", path: "/v1/clients/" + b, token: opTok},
	} {
		if r := f.do(q); r.status != 403 {
			t.Errorf("operator %s %s: %d", q.method, q.path, r.status)
		}
	}
	if r := f.call(b, "echo", `{}`); r.status != 200 {
		t.Errorf("client b after operator attempts: %d %s", r.status, r.body)
	}
}

// A chunked secrets body over the cap is refused and its value never echoed; nothing is stored.
func TestReviewSecretsChunkedOverCapAndRefusals(t *testing.T) {
	svc := hostService(t, runtime.SourceHost, nil)
	svc.HostSecrets().Open("s_aaa", "work")
	f := newFixture(t, func(o *Options) {
		o.Sessions = &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
		o.Secrets = svc.HostSecrets()
		o.MaxSecretsBytes = 1 << 10
		o.Mask = svc.Mask
	})
	big := `[{"name":"BIG","value":"` + handedValue + strings.Repeat("v", 4<<10) + `","domains":["a.test"]}]`
	// io.MultiReader hides the length, so the client sends the body chunked.
	st, _, body := rawDo(t, f, "PUT", "/v1/sessions/work/secrets", opTok, map[string]string{"Content-Type": "application/json"},
		io.MultiReader(strings.NewReader(big)))
	if st != 413 || strings.Contains(body, handedValue) {
		t.Errorf("chunked body over the cap: %d %s", st, body)
	}
	if svc.HostSecrets().Knows("work", "BIG") {
		t.Error("an oversized hand-over was stored")
	}
	for _, b := range []string{
		// Duplicate names, in any spelling.
		`[{"name":"P1","value":"` + handedValue + `","domains":["a.test"]},{"name":"p1","value":"` + handedValue2 + `","domains":["a.test"]}]`,
		// A value of the wrong type.
		`[{"name":"P1","value":48213377991,"domains":["a.test"]}]`,
		`[{"name":"P1","value":["` + handedValue + `"],"domains":["a.test"]}]`,
		// An invalid name next to a value.
		`[{"name":"!!","value":"` + handedValue2 + `","domains":["a.test"]}]`,
		// Not JSON at all, with the value at the error position.
		`[{"name":"P1","value":"` + handedValue + `"` + handedValue2,
	} {
		r := f.do(req{method: "PUT", path: "/v1/sessions/work/secrets", body: b, token: opTok})
		if r.status != 400 {
			t.Errorf("%.60s: %d %s", b, r.status, r.body)
		}
		for _, v := range []string{handedValue, handedValue2, "48213377991"} {
			if strings.Contains(r.body, v) {
				t.Errorf("a refusal echoed a value: %s", r.body)
			}
		}
	}
	// An empty list clears the set and reports none.
	if r := f.do(req{method: "PUT", path: "/v1/sessions/work/secrets", body: `[]`, token: opTok}); r.status != 200 || !strings.Contains(r.body, `"count":0`) {
		t.Errorf("empty list: %d %s", r.status, r.body)
	}
}

// Resuming with Last-Event-ID or since=N replays exactly the events after N, once.
func TestReviewStreamResumeIsExact(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) { o.Events = bus; o.Sessions = fs })
	c := f.client("")
	var seqs []uint64
	for range 5 {
		seqs = append(seqs, publish(bus, "s_aaa", "nav", `{}`))
	}
	for _, hdr := range []map[string]string{{"Last-Event-ID": itoa(seqs[1])}, nil} {
		path := "/v1/sessions/work/events"
		if hdr == nil {
			path += "?since=" + itoa(seqs[1])
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s := openStream(t, f, ctx, path, c, hdr)
		for _, want := range seqs[2:] {
			e, ok := s.next()
			if !ok || e.id != itoa(want) {
				t.Fatalf("%s %v: got %+v, want id %d", path, hdr, e, want)
			}
		}
		live := publish(bus, "s_aaa", "nav", `{}`)
		if e, _ := s.next(); e.id != itoa(live) {
			t.Errorf("first live event: %+v, want id %d", e, live)
		}
		seqs = append(seqs, live)
		cancel()
	}
}

// A reconnecting client may send a Last-Event-ID from before a restart of the service, larger
// than any seq the bus has handed out. The stream treats such a cursor as the bus does, as a
// reset: it reports a gap, then sends what the bus still keeps, then live events. Nothing is
// skipped silently.
func TestReviewStreamFutureCursorResets(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) { o.Events = bus; o.Sessions = fs })
	c := f.client("")
	kept := publish(bus, "s_aaa", "nav", `{}`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events", c, map[string]string{"Last-Event-ID": "100000"})
	live := publish(bus, "s_aaa", "nav", `{"to":"after"}`)
	want := []string{"gap", itoa(kept), itoa(live)}
	for _, w := range want {
		e, ok := s.next()
		if !ok {
			t.Fatalf("the stream stopped before %s after a stale Last-Event-ID", w)
		}
		got := e.id
		if e.name == "gap" {
			got = "gap"
		}
		if got != w {
			t.Fatalf("after a stale cursor: got %+v, want %s", e, w)
		}
	}
}

// With private reads on, a stream is refused for a session leased to another live agent, and a
// stream already open ends, with the reason, as soon as another agent leases the session: at
// the next ping, or before the next event, whichever comes first.
func TestReviewStreamPrivateReadsWhileOpen(t *testing.T) {
	for _, ping := range []time.Duration{20 * time.Millisecond, time.Hour} {
		bus := events.New(events.Config{})
		t.Cleanup(bus.Close)
		fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
		f := newFixture(t, func(o *Options) {
			o.Events = bus
			o.Sessions = fs
			o.PrivateReads = true
			o.PingInterval = ping
		})
		c := f.client("")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s := openStream(t, f, ctx, "/v1/sessions/work/events", c, nil)
		fs.set(session.Info{ID: "s_aaa", Name: "work", Lease: &session.LeaseInfo{Owner: "another agent", OwnerAlive: true}})
		if ping < time.Second {
			time.Sleep(200 * time.Millisecond) // several pings: time enough to notice the lease
		}
		publish(bus, "s_aaa", "nav", `{"to":"https://private.test/"}`)
		e, ok := s.next()
		if ok && strings.Contains(e.data, "private.test") {
			t.Errorf("ping %s: an event of a session leased to another agent reached the stream: %s", ping, e.data)
		}
		if !ok || e.name != "end" || !strings.Contains(e.data, "leased to another agent") {
			t.Errorf("ping %s: the stream did not end with the reason: %+v", ping, e)
		}
		cancel()
	}
}

// reviewService starts an engine with a config change and no browser.
func reviewService(t *testing.T, mut func(*config.Config)) *runtime.Service {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	mut(&cfg)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	svc, err := runtime.New(context.Background(), runtime.Options{Config: cfg, Dirs: dirs, Version: "test", NoVault: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(ctx)
	})
	return svc
}

// The MCP server serves only the tools in the mcp.tools setting, and the disabled-tool refusal
// tells the agent to ask for that setting to change. ForAgent takes the same filter from the
// service's config, so a tool the user turned off is off over HTTP too.
func TestReviewForAgentAppliesToolFilter(t *testing.T) {
	svc := reviewService(t, func(c *config.Config) { c.MCP.Tools = "session,profile" })
	ag := agent.New(svc)
	srv, err := ForAgent(ag, Options{AgentToken: agentTok, OperatorToken: opTok})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, srv: srv, ts: httptest.NewServer(srv)}
	t.Cleanup(func() {
		f.ts.Close()
		srv.Close()
	})
	c := f.client("")
	if r := f.call(c, "secret", `{"action":"list"}`); r.code() != "TOOL_DISABLED" || r.status != 403 {
		t.Errorf("a tool outside mcp.tools ran over HTTP: %d %s", r.status, r.body)
	}
	if r := f.call(c, "session", `{"action":"list"}`); r.status != 200 {
		t.Errorf("a tool in mcp.tools: %d %s", r.status, r.body)
	}
	r := f.do(req{method: "GET", path: "/v1/tools", token: agentTok})
	if strings.Contains(r.body, `"name":"secret"`) || !strings.Contains(r.body, `"name":"profile"`) {
		t.Errorf("the tool list ignores mcp.tools: %s", r.body)
	}
}
