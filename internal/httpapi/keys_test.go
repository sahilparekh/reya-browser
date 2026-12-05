package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// keyStore is an empty key store in a private directory.
func keyStore(t *testing.T) *apikey.Store {
	t.Helper()
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return apikey.Open(filepath.Join(dir, apikey.FileName))
}

func mkKey(t *testing.T, st *apikey.Store, name string, r apikey.Restrictions) (apikey.Key, string) {
	t.Helper()
	k, whole, err := st.Create(apikey.Spec{Name: name, Restrict: r})
	if err != nil {
		t.Fatal(err)
	}
	return k, whole
}

// at sends a request straight to the handler as if it came from peer (host:port), over TLS when
// tlsOn. The Host is a loopback name, which every setup accepts.
func (f *fixture) at(peer string, tlsOn bool, q req) resp {
	f.t.Helper()
	var body *strings.Reader
	if q.body != "" {
		body = strings.NewReader(q.body)
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(q.method, "http://127.0.0.1:9333"+q.path, body)
	r.RemoteAddr = peer
	if tlsOn {
		r.TLS = &tls.ConnectionState{}
	}
	if q.token != "" {
		r.Header.Set("Authorization", "Bearer "+q.token)
	}
	if q.client != "" {
		r.Header.Set(ClientHeader, q.client)
	}
	if q.body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range q.header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, r)
	out := resp{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.env)
	return out
}

// keyClient makes a client for a key over the loopback test server.
func (f *fixture) keyClient(key, name string) string {
	f.t.Helper()
	r := f.do(req{method: "POST", path: "/v1/clients", body: `{"name":"` + name + `"}`, token: key})
	var d struct {
		Client string `json:"client"`
		Owner  string `json:"owner"`
	}
	if r.status != 200 || json.Unmarshal(r.env.Data, &d) != nil || d.Client == "" {
		f.t.Fatalf("key client: %d %s", r.status, r.body)
	}
	return d.Client
}

// With a key store but no keys, everything on this machine works as before; a key works there
// too.
func TestKeysLoopbackUnchanged(t *testing.T) {
	st := keyStore(t)
	f := newFixture(t, func(o *Options) { o.Keys = st })
	c := f.client("plain")
	if r := f.call(c, "echo", `{"text":"x"}`); r.status != 200 || !r.env.OK {
		t.Fatalf("agent token on loopback: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "GET", path: "/v1/version", token: opTok}); r.status != 200 {
		t.Fatalf("operator token on loopback: %d", r.status)
	}
	r := f.do(req{method: "GET", path: "/v1/tools"})
	if r.status != 401 || r.code() != "UNAUTHORIZED" || r.env.Error.Hint != "Send Authorization: Bearer <token>, with the token from the service's token file." {
		t.Fatalf("no token: %d %s", r.status, r.body)
	}
	_, key := mkKey(t, st, "local", apikey.Restrictions{})
	kc := f.keyClient(key, "k")
	if r := f.do(req{method: "POST", path: "/v1/echo", body: `{"text":"y"}`, token: key, client: kc}); r.status != 200 {
		t.Fatalf("key on loopback: %d %s", r.status, r.body)
	}
}

// Remote requests: TLS (or the explicit opt-out), API keys for agents, the tokens only when
// allowed.
func TestRemoteRules(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "remote", apikey.Restrictions{})
	const peer = "203.0.113.7:40000"
	type flags struct{ insecure, agentRemote, opRemote bool }
	cases := []struct {
		name  string
		fl    flags
		tls   bool
		tok   string
		path  string
		code  string
		state int
	}{
		{"plain http refused", flags{}, false, key, "/v1/version", "TLS_REQUIRED", 403},
		{"plain http refused before auth", flags{}, false, "", "/v1/version", "TLS_REQUIRED", 403},
		{"key over tls", flags{}, true, key, "/v1/version", "", 200},
		{"key with insecure_remote", flags{insecure: true}, false, key, "/v1/version", "", 200},
		{"agent token remote refused", flags{}, true, agentTok, "/v1/version", "REMOTE_KEY_REQUIRED", 403},
		{"agent token remote allowed", flags{agentRemote: true}, true, agentTok, "/v1/version", "", 200},
		{"operator token remote refused", flags{}, true, opTok, "/v1/version", "OPERATOR_LOCAL_ONLY", 403},
		{"operator token remote allowed", flags{opRemote: true}, true, opTok, "/v1/version", "", 200},
		{"no credential", flags{}, true, "", "/v1/version", "UNAUTHORIZED", 401},
		{"key on an operator route", flags{opRemote: true}, true, key, "/v1/admin/shutdown", "OPERATOR_ONLY", 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, func(o *Options) {
				o.Keys, o.InsecureRemote, o.AgentTokenRemote, o.OperatorRemote = st, c.fl.insecure, c.fl.agentRemote, c.fl.opRemote
			})
			method := "GET"
			if strings.Contains(c.path, "admin") {
				method = "POST"
			}
			r := f.at(peer, c.tls, req{method: method, path: c.path, token: c.tok})
			if r.status != c.state || r.code() != c.code {
				t.Fatalf("%d %s", r.status, r.body)
			}
		})
	}
}

// Forwarding headers are believed from trusted proxies only; from anyone else they make the
// request remote and are ignored for its address.
func TestTrustedProxyAndSpoofedForwarding(t *testing.T) {
	st := keyStore(t)
	_, inNet := mkKey(t, st, "office", apikey.Restrictions{CIDRs: []string{"203.0.113.0/24"}})
	_, tenNet := mkKey(t, st, "ten", apikey.Restrictions{CIDRs: []string{"10.0.0.0/8"}})
	_, loop := mkKey(t, st, "loop", apikey.Restrictions{CIDRs: []string{"127.0.0.1", "::1"}})
	_, plain := mkKey(t, st, "plain", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("192.0.2.10/32")}
	})
	https := map[string]string{"X-Forwarded-Proto": "https"}
	with := func(m map[string]string, kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range m {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	cases := []struct {
		name, peer, tok string
		hdr             map[string]string
		tls             bool
		code            string
	}{
		{"trusted proxy, client in the key's network", "127.0.0.1:5000", inNet, with(https, "X-Forwarded-For", "203.0.113.9"), false, ""},
		{"trusted proxy, client outside", "127.0.0.1:5000", tenNet, with(https, "X-Forwarded-For", "203.0.113.9"), false, "UNAUTHORIZED"},
		{"client-supplied hop is not the client", "127.0.0.1:5000", tenNet, with(https, "X-Forwarded-For", "10.0.0.5, 203.0.113.9"), false, "UNAUTHORIZED"},
		{"chain of trusted proxies", "127.0.0.1:5000", inNet, with(https, "X-Forwarded-For", "203.0.113.9, 192.0.2.10"), false, ""},
		{"trusted proxy over http", "127.0.0.1:5000", inNet, map[string]string{"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "http"}, false, "TLS_REQUIRED"},
		{"trusted proxy without a scheme", "127.0.0.1:5000", inNet, map[string]string{"X-Forwarded-For": "203.0.113.9"}, false, "TLS_REQUIRED"},
		{"proxied requests are remote", "127.0.0.1:5000", agentTok, with(https, "X-Forwarded-For", "127.0.0.1"), false, "REMOTE_KEY_REQUIRED"},
		{"spoofed from an untrusted peer", "198.51.100.7:5000", tenNet, with(https, "X-Forwarded-For", "10.0.0.5"), true, "UNAUTHORIZED"},
		{"untrusted peer's own address counts", "203.0.113.50:5000", inNet, with(https, "X-Forwarded-For", "10.0.0.5"), true, ""},
		{"untrusted proxy on loopback makes it remote", "[::1]:5000", agentTok, map[string]string{"X-Forwarded-For": "203.0.113.9"}, true, "REMOTE_KEY_REQUIRED"},
		{"untrusted proxy on loopback, plain http", "[::1]:5000", loop, map[string]string{"X-Real-IP": "203.0.113.9"}, false, "TLS_REQUIRED"},
		{"loopback key on loopback", "[::1]:5000", loop, nil, false, ""},
		{"a trusted proxy's own request is remote", "127.0.0.1:5000", agentTok, nil, true, "REMOTE_KEY_REQUIRED"},
		{"a trusted proxy's own request needs TLS", "127.0.0.1:5000", loop, nil, false, "TLS_REQUIRED"},
		{"no forwarding header: the client is unknown", "127.0.0.1:5000", loop, nil, true, "UNAUTHORIZED"},
		{"X-Real-IP from a trusted proxy", "127.0.0.1:5000", inNet, with(https, "X-Real-IP", "203.0.113.9"), false, ""},
		{"X-Real-IP outside the key's network", "127.0.0.1:5000", tenNet, with(https, "X-Real-IP", "203.0.113.9"), false, "UNAUTHORIZED"},
		{"Forwarded for= from a trusted proxy", "127.0.0.1:5000", inNet, map[string]string{"Forwarded": `for="203.0.113.9:4711";proto=https`}, false, ""},
		{"Forwarded for= outside", "127.0.0.1:5000", loop, map[string]string{"Forwarded": "for=203.0.113.9;proto=https"}, false, "UNAUTHORIZED"},
		{"X-Forwarded-For with a port", "127.0.0.1:5000", inNet, with(https, "X-Forwarded-For", "203.0.113.9:5555"), false, ""},
		{"X-Forwarded-For bracketed IPv6", "127.0.0.1:5000", loop, with(https, "X-Forwarded-For", "[2001:db8::1]:443"), false, "UNAUTHORIZED"},
		{"X-Forwarded-For unparseable", "127.0.0.1:5000", loop, with(https, "X-Forwarded-For", "unknown"), false, "UNAUTHORIZED"},
		{"X-Forwarded-For unparseable, no CIDR", "127.0.0.1:5000", plain, with(https, "X-Forwarded-For", "unknown"), false, ""},
		{"an undeclared local proxy's client is unknown", "[::1]:5000", loop, map[string]string{"X-Forwarded-For": "127.0.0.1"}, true, "UNAUTHORIZED"},
		{"loopback key from far", "203.0.113.50:5000", loop, nil, true, "UNAUTHORIZED"},
	}
	for _, c := range cases {
		r := f.at(c.peer, c.tls, req{method: "GET", path: "/v1/version", token: c.tok, header: c.hdr})
		if r.code() != c.code {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
}

// operatorPath fills a route pattern's wildcards.
func operatorPath(p string) string {
	return regexp.MustCompile(`\{[a-z]+(\.\.\.)?\}`).ReplaceAllString(p, "x")
}

// An API key reaches no route but the agent's: every operator route answers OPERATOR_ONLY
// without running, whatever the path's spelling. The table comes from the server itself, so a new
// route is covered as soon as it exists.
func TestKeyReachesNoOperatorRoute(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "agent", apikey.Restrictions{})
	var stops atomic.Int32
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.OnShutdown = func() { stops.Add(1) }
	})
	agentRoutes := 0
	for _, e := range f.srv.table {
		if strings.Contains(strings.ToLower(e.pattern), "key") {
			t.Errorf("a route manages keys: %s", e.pattern)
		}
		for m, h := range e.route {
			path := operatorPath(e.pattern)
			switch h.class {
			case classOperator:
				r := f.do(req{method: m, path: path, token: key})
				if r.status != 403 || (m != "HEAD" && r.code() != "OPERATOR_ONLY") {
					t.Errorf("%s %s with a key: %d %s", m, e.pattern, r.status, r.body)
				}
			case classAgent, classAny:
				agentRoutes++
			default:
				t.Errorf("%s %s has no class", m, e.pattern)
			}
		}
	}
	if agentRoutes == 0 || len(f.srv.table) < 20 {
		t.Fatalf("the route table looks empty: %d routes", len(f.srv.table))
	}
	// Spellings of the stop route.
	c := f.keyClient(key, "k")
	for _, p := range []string{"/v1/admin/shutdown/", "/v1//admin/shutdown", "/v1/./admin/shutdown", "/v1/admin%2Fshutdown",
		"/v1/x/../admin/shutdown", "/v1/ADMIN/shutdown", "/v1/admin"} {
		r := f.do(req{method: "POST", path: p, token: key, client: c, body: "{}"})
		if r.status == 200 && r.env.OK {
			t.Errorf("%s answered %d %s", p, r.status, r.body)
		}
	}
	// Tool names that look like routes.
	for _, tool := range []string{"admin", "shutdown", "metrics", "auth", "keys"} {
		r := f.do(req{method: "POST", path: "/v1/" + tool, token: key, client: c, body: "{}"})
		if r.env.OK {
			t.Errorf("tool %s answered %s", tool, r.body)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if stops.Load() != 0 {
		t.Fatal("a key stopped the service")
	}
}

// A key's own view: GET /v1/auth names it and its limits, never a digest or a secret; health
// tells a key's holder nothing about the process.
func TestKeyWhoAmIAndHealth(t *testing.T) {
	st := keyStore(t)
	k, key := mkKey(t, st, "who", apikey.Restrictions{Tools: []string{"echo"}, MaxSessions: 2})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	r := f.do(req{method: "GET", path: "/v1/auth", token: key})
	if r.status != 200 || !strings.Contains(r.body, k.ID) || !strings.Contains(r.body, `"credential":"key"`) ||
		!strings.Contains(r.body, `"max_sessions":2`) {
		t.Fatalf("whoami: %s", r.body)
	}
	if strings.Contains(r.body, k.Hash) || strings.Contains(r.body, key) || strings.Contains(r.body, "hash") {
		t.Fatalf("whoami leaks: %s", r.body)
	}
	if r := f.do(req{method: "GET", path: "/v1/auth", token: opTok}); r.status != 403 {
		t.Fatalf("operator on whoami: %d", r.status)
	}
	h := f.do(req{method: "GET", path: "/health", token: key})
	if h.status != 200 || strings.Contains(h.body, "pid") || strings.Contains(h.body, "listeners") {
		t.Fatalf("health for a key: %s", h.body)
	}
	if h := f.do(req{method: "GET", path: "/health", token: agentTok}); !strings.Contains(h.body, "pid") {
		t.Fatalf("health for the agent token changed: %s", h.body)
	}
}

// A key's tool list narrows the service's; clients belong to the credential that made them.
func TestKeyToolsAndClients(t *testing.T) {
	st := keyStore(t)
	_, a := mkKey(t, st, "a", apikey.Restrictions{Tools: []string{"echo"}})
	_, b := mkKey(t, st, "b", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	ca := f.keyClient(a, "a")
	cb := f.keyClient(b, "b")
	tok := f.client("t")
	r := f.do(req{method: "GET", path: "/v1/tools", token: a})
	if !strings.Contains(r.body, `"echo"`) || strings.Contains(r.body, `"whoami"`) {
		t.Fatalf("tools of a: %s", r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/whoami", token: a, client: ca, body: "{}"}); r.code() != "TOOL_DISABLED" {
		t.Fatalf("a narrowed tool: %s", r.body)
	}
	r = f.do(req{method: "POST", path: "/v1/whoami", token: b, client: cb, body: "{}"})
	var d struct {
		Ctx string `json:"ctx"`
	}
	_ = json.Unmarshal(r.env.Data, &d)
	if !strings.HasPrefix(d.Ctx, "api:"+apikey.IDOf(b)+":b:") {
		t.Fatalf("owner of a key's client: %s", r.body)
	}
	// Another credential's client is unknown, for calls, pings and ends alike.
	for _, x := range []struct{ tok, client string }{{a, cb}, {b, ca}, {agentTok, ca}, {a, tok}} {
		if r := f.do(req{method: "POST", path: "/v1/echo", token: x.tok, client: x.client, body: "{}"}); r.code() != "CLIENT_UNKNOWN" {
			t.Errorf("call with another's client: %s", r.body)
		}
		if r := f.do(req{method: "POST", path: "/v1/clients/" + x.client + "/ping", token: x.tok}); r.code() != "CLIENT_UNKNOWN" {
			t.Errorf("ping of another's client: %s", r.body)
		}
		if r := f.do(req{method: "DELETE", path: "/v1/clients/" + x.client, token: x.tok}); r.code() != "CLIENT_UNKNOWN" {
			t.Errorf("end of another's client: %s", r.body)
		}
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", token: a, client: ca, body: "{}"}); r.status != 200 {
		t.Fatalf("a's own client after the attempts: %s", r.body)
	}
}

// Every refused credential gets the same answer, whatever was wrong with it.
func TestRefusalsAreUniform(t *testing.T) {
	st := keyStore(t)
	k, good := mkKey(t, st, "good", apikey.Restrictions{})
	_, revoked := mkKey(t, st, "gone", apikey.Restrictions{})
	if _, err := st.Revoke("gone"); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Hour)
	_, expired, err := st.Create(apikey.Spec{Name: "old", Expires: &exp})
	if err != nil {
		t.Fatal(err)
	}
	st.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	_, other, _ := apikey.Generate()
	wrongSecret := apikey.Prefix + k.ID + other[len(apikey.Prefix)+16:]
	_, cidr := mkKey(t, st, "far", apikey.Restrictions{CIDRs: []string{"10.0.0.0/8"}})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	var bodies []string
	for _, tok := range []string{"x", agentTok + "x", other, wrongSecret, revoked, expired, cidr, "rbk_" + strings.Repeat("0", 60)} {
		for _, peer := range []string{"127.0.0.1:1", "203.0.113.5:1"} {
			r := f.at(peer, true, req{method: "GET", path: "/v1/version", token: tok})
			if r.status != 401 {
				t.Fatalf("%q from %s: %d %s", tok, peer, r.status, r.body)
			}
			bodies = append(bodies, r.body+r.header.Get("WWW-Authenticate")+r.header.Get("X-Reya-Error"))
		}
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Fatalf("answers differ:\n%s\n%s", bodies[0], b)
		}
	}
	if r := f.at("203.0.113.5:1", true, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("good key: %s", r.body)
	}
}

// A source that keeps sending bad credentials is locked out; other sources, and the key it
// guessed at, are not. The global budget holds back refusals only.
func TestLockoutAndGlobalLimit(t *testing.T) {
	defer func(a int, g int) { lockAfter, globalFailRate = a, g }(lockAfter, globalFailRate)
	lockAfter, globalFailRate = 3, 1000
	st := keyStore(t)
	k, good := mkKey(t, st, "victim", apikey.Restrictions{})
	_, other, _ := apikey.Generate()
	guess := apikey.Prefix + k.ID + other[len(apikey.Prefix)+16:]
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	sub := bus.Subscribe(events.Filter{Session: events.AllSessions, Types: []string{EventAuthFailed, EventAuthLocked}}, 64)
	defer sub.Close()
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.Publish = func(e events.Event) { bus.Publish(e) }
	})
	const attacker, victim = "198.51.100.66:1", "203.0.113.20:1"
	for i := 0; i < 2; i++ {
		if r := f.at(attacker, true, req{method: "GET", path: "/v1/version", token: guess}); r.status != 401 {
			t.Fatalf("guess %d: %d", i, r.status)
		}
	}
	r := f.at(attacker, true, req{method: "GET", path: "/v1/version", token: guess})
	if r.status != 429 || r.code() != "AUTH_LOCKED" || r.header.Get("Retry-After") == "" {
		t.Fatalf("lockout: %d %s", r.status, r.body)
	}
	// Locked: its refusals say so; a valid credential from the same address (NAT, a gateway)
	// is not held back.
	if r := f.at(attacker, true, req{method: "GET", path: "/v1/version", token: "rbk_nope-at-all"}); r.code() != "AUTH_LOCKED" {
		t.Fatalf("another bad credential from a locked source: %s", r.body)
	}
	if r := f.at(attacker, true, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("valid key from a locked source: %s", r.body)
	}
	// The key whose id was guessed works from everywhere else.
	if r := f.at(victim, true, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("victim locked out: %s", r.body)
	}
	// An IPv6 neighbour in the same /64 shares the lock; this machine is never locked.
	for i := 0; i < 3; i++ {
		f.at("[2001:db8:1:2::1]:1", true, req{method: "GET", path: "/v1/version", token: guess})
	}
	if r := f.at("[2001:db8:1:2::99]:1", true, req{method: "GET", path: "/v1/version", token: guess}); r.code() != "AUTH_LOCKED" {
		t.Fatalf("same /64: %s", r.body)
	}
	if r := f.at("[2001:db8:1:3::99]:1", true, req{method: "GET", path: "/v1/version", token: guess}); r.code() != "UNAUTHORIZED" {
		t.Fatalf("another /64: %s", r.body)
	}
	for i := 0; i < 10; i++ {
		f.at("127.0.0.1:1", false, req{method: "GET", path: "/v1/version", token: guess})
	}
	if r := f.at("127.0.0.1:1", false, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("loopback locked: %s", r.body)
	}
	// Missing credentials are not guesses (probes, health checks).
	for i := 0; i < 10; i++ {
		f.at("192.0.2.200:1", true, req{method: "GET", path: "/v1/version"})
	}
	if r := f.at("192.0.2.200:1", true, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("missing credentials locked a source: %s", r.body)
	}
	// Events: the refusals and the lockout, with no secret in them.
	seen := map[string]bool{}
	timeout := time.After(2 * time.Second)
	for !(seen[EventAuthFailed] && seen[EventAuthLocked]) {
		select {
		case e := <-sub.C():
			seen[e.Type] = true
			if strings.Contains(string(e.Data), guess[20:]) || strings.Contains(string(e.Data), good[20:]) {
				t.Fatalf("an event carries a secret: %s", e.Data)
			}
			if e.Type == EventAuthFailed && !strings.Contains(string(e.Data), k.ID) {
				t.Errorf("the refusal does not name the key guessed at: %s", e.Data)
			}
		case <-timeout:
			t.Fatalf("events seen: %v", seen)
		}
	}

	// The global budget: past it, refusals from fresh sources are held back too; a valid key is not.
	globalFailRate = 2
	f2 := newFixture(t, func(o *Options) { o.Keys = st })
	codes := []string{}
	for i := 0; i < 4; i++ {
		r := f2.at("192.0.2."+string(rune('1'+i))+":1", true, req{method: "GET", path: "/v1/version", token: guess})
		codes = append(codes, r.code())
	}
	if !slices.Contains(codes, "AUTH_LOCKED") || codes[0] != "UNAUTHORIZED" {
		t.Fatalf("global budget: %v", codes)
	}
	if r := f2.at("192.0.2.77:1", true, req{method: "GET", path: "/v1/version", token: good}); r.status != 200 {
		t.Fatalf("valid key held back by the global budget: %s", r.body)
	}
	// Metrics count by reason.
	var buf strings.Builder
	_ = f.srv.auth.metrics.reg.WriteText(&buf)
	if !strings.Contains(buf.String(), `reya_api_auth_refused_total{reason="mismatch"}`) ||
		!strings.Contains(buf.String(), `reya_api_key_requests_total{key="`+k.ID+`"}`) {
		t.Fatalf("metrics:\n%s", buf.String())
	}
}

// A key's request budget: past its burst it waits; another key does not.
func TestKeyRateLimit(t *testing.T) {
	st := keyStore(t)
	_, slow := mkKey(t, st, "slow", apikey.Restrictions{Rate: 60})
	_, fast := mkKey(t, st, "fast", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	ok := 0
	var last resp
	for i := 0; i < 15; i++ {
		last = f.do(req{method: "GET", path: "/v1/version", token: slow})
		if last.status == 200 {
			ok++
		}
	}
	if ok != 10 || last.status != 429 || last.code() != "RATE_LIMITED" || last.header.Get("Retry-After") == "" {
		t.Fatalf("%d ok, last %d %s", ok, last.status, last.body)
	}
	if r := f.do(req{method: "GET", path: "/v1/version", token: fast}); r.status != 200 {
		t.Fatalf("another key: %d", r.status)
	}
}

// Revoking a key ends its open event streams and clients at once, closes its sessions, and
// refuses its next request; rotating ends the streams opened with the old secret and keeps the
// clients; expiry acts like revocation.
func TestKeyRevocationMidStream(t *testing.T) {
	st := keyStore(t)
	ka, a := mkKey(t, st, "a", apikey.Restrictions{})
	kb, b := mkKey(t, st, "b", apikey.Restrictions{})
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work", Key: ka.ID}, {ID: "s_bbb", Name: "other", Key: kb.ID},
		{ID: "s_ccc", Name: "left", Key: ka.ID}}}
	f := newFixture(t, func(o *Options) {
		o.Keys, o.Events, o.Sessions = st, bus, fs
		o.KeyCheck = 20 * time.Millisecond
		o.PingInterval = time.Hour
	})
	ca := f.keyClient(a, "a")
	cb := f.keyClient(b, "b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sa := openKeyStream(t, f, ctx, "/v1/sessions/work/events", a, ca)
	sb := openKeyStream(t, f, ctx, "/v1/sessions/other/events", b, cb)

	if _, err := st.Revoke(ka.ID); err != nil {
		t.Fatal(err)
	}
	e := nextEnd(t, sa)
	if !strings.Contains(e.data, endKey) {
		t.Fatalf("a's stream ended with %+v", e)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", token: a, client: ca, body: "{}"}); r.status != 401 {
		t.Fatalf("revoked key: %d %s", r.status, r.body)
	}
	waitFor(t, func() bool {
		for _, c := range f.endedCallers() {
			if strings.HasPrefix(c.Owner, "api:"+ka.ID+":") {
				return true
			}
		}
		return false
	}, "a's client was not ended")
	waitFor(t, func() bool {
		cl := fs.closed()
		return slices.Contains(cl, "work/force=true/human=true") && slices.Contains(cl, "left/force=true/human=true")
	}, "a's sessions were not closed")
	if slices.Contains(fs.closed(), "other/force=true/human=true") {
		t.Fatal("b's session was closed")
	}
	// b goes on.
	publish(bus, "s_bbb", "nav", `{}`)
	if e, ok := sb.next(); !ok || !strings.Contains(e.data, "nav") {
		t.Fatalf("b's stream: %+v", e)
	}

	// Rotation: b's stream ends, its client stays and works with the new secret.
	_, b2, err := st.Rotate(kb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if e := nextEnd(t, sb); !strings.Contains(e.data, endKey) {
		t.Fatalf("b's stream after rotation: %+v", e)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", token: b, client: cb, body: "{}"}); r.status != 401 {
		t.Fatalf("old secret: %d", r.status)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", token: b2, client: cb, body: "{}"}); r.status != 200 {
		t.Fatalf("new secret on the same client: %d %s", r.status, r.body)
	}

	// Expiry.
	exp := time.Now().Add(time.Hour)
	kc, c, err := st.Create(apikey.Spec{Name: "c", Expires: &exp})
	if err != nil {
		t.Fatal(err)
	}
	fs.set(append(fs.List(session.Caller{}).Sessions, session.Info{ID: "s_ddd", Name: "brief", Key: kc.ID})...)
	cc := f.keyClient(c, "c")
	sc := openKeyStream(t, f, ctx, "/v1/sessions/brief/events", c, cc)
	st.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	if e := nextEnd(t, sc); !strings.Contains(e.data, endKey) {
		t.Fatalf("c's stream after expiry: %+v", e)
	}
	if r := f.do(req{method: "GET", path: "/v1/version", token: c}); r.status != 401 {
		t.Fatalf("expired key: %d", r.status)
	}
}

func openKeyStream(t *testing.T, f *fixture, ctx context.Context, path, key, client string) *sse {
	t.Helper()
	return openStream(t, f, ctx, path, client, map[string]string{"Authorization": "Bearer " + key})
}

func nextEnd(t *testing.T, s *sse) sseEvent {
	t.Helper()
	done := make(chan sseEvent, 1)
	go func() {
		for {
			e, ok := s.next()
			if !ok || e.name == "end" {
				done <- e
				return
			}
		}
	}()
	select {
	case e := <-done:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
	return sseEvent{}
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The dashboard is not served to forwarded requests unless dashboard.allow_remote.
func TestDashboardNotForwarded(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Dashboard = fakeDash{} })
	if r := f.at("127.0.0.1:1", false, req{method: "GET", path: "/ui/"}); r.status != 299 {
		t.Fatalf("local dashboard: %d %s", r.status, r.body)
	}
	r := f.at("127.0.0.1:1", false, req{method: "GET", path: "/ui/", header: map[string]string{"X-Forwarded-For": "203.0.113.1"}})
	if r.status != 404 || !strings.Contains(r.body, "this machine only") {
		t.Fatalf("forwarded dashboard: %d %s", r.status, r.body)
	}
	f2 := newFixture(t, func(o *Options) { o.Dashboard, o.DashboardRemote = fakeDash{}, true })
	if r := f2.at("127.0.0.1:1", false, req{method: "GET", path: "/ui/", header: map[string]string{"X-Forwarded-For": "203.0.113.1"}}); r.status != 299 {
		t.Fatalf("allowed remote dashboard: %d", r.status)
	}
}

type fakeDash struct{}

func (fakeDash) ServeHTTP(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) }
func (fakeDash) NewLogin(string) (string, time.Duration)          { return "/ui/login", time.Minute }
func (fakeDash) SignOutAll() int                                  { return 0 }
func (fakeDash) Close()                                           {}

// A key's calls stay within what is its own: the profiles it may use, and no replay scripts.
func TestKeyGuard(t *testing.T) {
	st := keyStore(t)
	_, some := mkKey(t, st, "some", apikey.Restrictions{Profiles: []string{"work"}})
	_, any := mkKey(t, st, "any", apikey.Restrictions{Profiles: []string{"*"}})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	cs, ca := f.keyClient(some, "s"), f.keyClient(any, "a")
	cases := []struct {
		key, client, tool, args, code string
	}{
		{some, cs, "profile", `{"action":"list"}`, "PROFILE_NOT_ALLOWED"},
		{some, cs, "profile", `{"action":"get","name":"home"}`, "PROFILE_NOT_ALLOWED"},
		{some, cs, "profile", `{"action":"clone","name":"work","to":"home"}`, "PROFILE_NOT_ALLOWED"},
		{some, cs, "profile", `{"action":"get","Name":"home"}`, "PROFILE_NOT_ALLOWED"},
		{some, cs, "profile", `{"action":"get","name":"work"}`, "UNKNOWN_TOOL"},
		{any, ca, "profile", `{"action":"list"}`, "UNKNOWN_TOOL"},
		{some, cs, "record", `{"action":"save","name":"x"}`, "TOOL_DISABLED"},
		{any, ca, "record", `{"action":"run","name":"x"}`, "TOOL_DISABLED"},
		{any, ca, "record", `{"action":"log"}`, "UNKNOWN_TOOL"},
		{agentTok, f.client("t"), "record", `{"action":"run","name":"x"}`, "UNKNOWN_TOOL"},
	}
	for _, c := range cases {
		r := f.do(req{method: "POST", path: "/v1/" + c.tool, token: c.key, client: c.client, body: c.args})
		if r.code() != c.code {
			t.Errorf("%s %s: %s", c.tool, c.args, r.body)
		}
	}
}

// Rotating a key ends the calls made with its old secret; calls with the new secret run.
func TestRotationEndsInFlightCalls(t *testing.T) {
	st := keyStore(t)
	k, old := mkKey(t, st, "rot", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.KeyCheck = 20 * time.Millisecond
	})
	c := f.keyClient(old, "r")
	done := make(chan resp, 1)
	go func() {
		done <- f.do(req{method: "POST", path: "/v1/slow", token: old, client: c, body: `{"ms":60000,"tag":"rotation-call"}`})
	}()
	select {
	case tag := <-slowStarted:
		if tag != "rotation-call" {
			t.Fatalf("started %s", tag)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not start")
	}
	_, fresh, err := st.Rotate(k.ID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.env.OK {
			t.Fatalf("the old secret's call finished: %s", r.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the old secret's call kept running after rotation")
	}
	<-slowEnded
	if r := f.do(req{method: "POST", path: "/v1/slow", token: fresh, client: c, body: `{"ms":1}`}); r.status != 200 {
		t.Fatalf("the new secret on the same client: %s", r.body)
	}
}

// A key file that cannot be read refuses every key but ends nothing: sessions and clients stay,
// and work again once the file is fixed.
func TestUnreadableKeyFileClosesNothing(t *testing.T) {
	st := keyStore(t)
	k, key := mkKey(t, st, "a", apikey.Restrictions{})
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work", Key: k.ID}}}
	f := newFixture(t, func(o *Options) {
		o.Keys, o.Sessions = st, fs
		o.KeyCheck = 10 * time.Millisecond
	})
	c := f.keyClient(key, "a")
	if err := permtest.Chmod(st.Path(), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := f.do(req{method: "GET", path: "/v1/version", token: key}); r.status != 401 {
		t.Fatalf("a key while the file is unsafe: %d", r.status)
	}
	if h := f.do(req{method: "GET", path: "/health", token: agentTok}); !strings.Contains(h.body, "api_keys_error") {
		t.Fatalf("health does not say the key file is unusable: %s", h.body)
	}
	time.Sleep(200 * time.Millisecond) // several watcher rounds
	if cl := fs.closed(); len(cl) > 0 {
		t.Fatalf("sessions closed while the file could not be read: %v", cl)
	}
	if err := permtest.Chmod(st.Path(), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := f.do(req{method: "POST", path: "/v1/echo", token: key, client: c, body: "{}"}); r.status != 200 {
		t.Fatalf("the client after the file was fixed: %s", r.body)
	}
}

// A key has its share of the clients and event streams; keys together leave some for this
// machine.
func TestKeyShares(t *testing.T) {
	st := keyStore(t)
	_, a := mkKey(t, st, "a", apikey.Restrictions{})
	_, b := mkKey(t, st, "b", apikey.Restrictions{MaxClients: 10})
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work", Key: apikey.IDOf(a)}}}
	f := newFixture(t, func(o *Options) {
		o.Keys, o.Events, o.Sessions = st, bus, fs
		o.MaxClients, o.MaxStreams = 8, 8
		o.PingInterval = time.Hour
	})
	var ca string
	for i := 0; i < 2; i++ {
		ca = f.keyClient(a, "a")
	}
	if r := f.do(req{method: "POST", path: "/v1/clients", token: a, body: `{"name":"a"}`}); r.code() != "API_BUSY" ||
		!strings.Contains(r.body, "this API key") {
		t.Fatalf("a's third client: %s", r.body)
	}
	for i := 0; i < 4; i++ {
		f.keyClient(b, "b")
	}
	if r := f.do(req{method: "POST", path: "/v1/clients", token: b, body: `{"name":"b"}`}); r.code() != "API_BUSY" ||
		!strings.Contains(r.body, "API keys have") {
		t.Fatalf("keys past their share: %s", r.body)
	}
	f.client("local") // this machine still gets clients
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	openKeyStream(t, f, ctx, "/v1/sessions/work/events", a, ca)
	openKeyStream(t, f, ctx, "/v1/sessions/work/events", a, ca)
	hr, _ := http.NewRequestWithContext(ctx, "GET", f.ts.URL+"/v1/sessions/work/events", nil)
	hr.Header.Set("Authorization", "Bearer "+a)
	hr.Header.Set(ClientHeader, ca)
	res, err := f.ts.Client().Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode == 200 {
		t.Fatal("a key opened more than its share of streams")
	}
}

// A key with a list of secrets sees and types only those.
func TestKeySecretList(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "s", apikey.Restrictions{Secrets: []string{"acme password"}})
	_, all := mkKey(t, st, "all", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	c, ca := f.keyClient(key, "s"), f.keyClient(all, "a")
	for _, tc := range []struct{ key, client, tool, args, code string }{
		{key, c, "secret", `{"action":"list"}`, "SECRET_NOT_ALLOWED"},
		{key, c, "secret", `{"action":"describe","name":"OTHER"}`, "SECRET_NOT_ALLOWED"},
		{key, c, "secret", `{"action":"describe","Name":"OTHER","name":"ACME_PASSWORD"}`, "SECRET_NOT_ALLOWED"},
		{key, c, "secret", `{"action":"describe","name":"acme-password"}`, "UNKNOWN_TOOL"},
		{key, c, "fill", `{"fields":[{"target":"e1","value":"<secret>OTHER</secret>"}]}`, "SECRET_NOT_ALLOWED"},
		{key, c, "fill", `{"value":"<secret>OTHER</secret>"}`, "SECRET_NOT_ALLOWED"},
		{key, c, "batch", `{"steps":[{"tool":"fill","args":{"value":"<totp>OTHER</totp>"}}]}`, "SECRET_NOT_ALLOWED"},
		{key, c, "fill", `{"value":"<secret>ACME_PASSWORD</secret>"}`, "UNKNOWN_TOOL"},
		{all, ca, "secret", `{"action":"list"}`, "UNKNOWN_TOOL"},
	} {
		r := f.do(req{method: "POST", path: "/v1/" + tc.tool, token: tc.key, client: tc.client, body: tc.args})
		if r.code() != tc.code {
			t.Errorf("%s %s: %s", tc.tool, tc.args, r.body)
		}
	}
}

// A client's API key limits are the key's current ones, not those it had when it started.
func TestClientLimitsFollowTheKey(t *testing.T) {
	st := keyStore(t)
	k, key := mkKey(t, st, "l", apikey.Restrictions{MaxSessions: 1})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	id := f.keyClient(key, "l")
	c := f.srv.clients.acquireFor(id, principal{kind: credKey, key: k})
	defer f.srv.clients.release(c)
	k.Restrict.MaxSessions, k.Restrict.Profiles = 3, []string{"work"}
	cl := c.callerFor(principal{kind: credKey, key: k})
	if cl.Limits == nil || cl.Limits.MaxSessions != 3 || len(cl.Limits.Profiles) != 1 || cl.Tenant != k.ID {
		t.Fatalf("limits: %+v", cl)
	}
}
