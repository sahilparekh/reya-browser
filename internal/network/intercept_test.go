package network

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

type routerRig struct {
	*rig
	router *Router
}

func newRouterRig(t *testing.T) *routerRig {
	g := newRig(t, Config{})
	router := NewRouter(RouterConfig{Recorder: g.rec, Bus: g.bus, Session: "s_test"})
	t.Cleanup(router.Close)
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	return &routerRig{rig: g, router: router}
}

func (g *routerRig) paused(id, url, method, typ string, extra map[string]any) {
	p := map[string]any{
		"requestId": id, "frameId": "T-S1", "resourceType": typ, "networkId": "N" + id,
		"request": map[string]any{"url": url, "method": method, "headers": map[string]any{"Accept": "*/*", "X-Old": "1"}},
	}
	for k, v := range extra {
		p[k] = v
	}
	g.emit("S1", "Fetch.requestPaused", p)
}

// answer waits for the Fetch answer to the paused request id.
func (g *routerRig) answer(id string) cdptest.Request {
	g.t.Helper()
	r, err := g.fake.WaitRequest(g.ctx, func(r cdptest.Request) bool {
		if !strings.HasPrefix(r.Method, "Fetch.") || r.Method == "Fetch.enable" || r.Method == "Fetch.disable" {
			return false
		}
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = r.Decode(&p)
		return p.RequestID == id
	})
	if err != nil {
		g.t.Fatalf("no answer for %s: %v", id, err)
	}
	return r
}

func lastEnable(g *routerRig) map[string]any {
	var last map[string]any
	for _, r := range g.fake.Requests() {
		if r.Method == "Fetch.enable" {
			last = map[string]any{}
			_ = r.Decode(&last)
		}
	}
	return last
}

func TestNoFetchWithoutRules(t *testing.T) {
	g := newRouterRig(t)
	if n := g.fake.Count("Fetch.enable"); n != 0 {
		t.Fatalf("Fetch enabled with no rules (%d)", n)
	}
}

func TestBlockRulePatternsAndAnswer(t *testing.T) {
	g := newRouterRig(t)
	info, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/analytics/**", Do: DoBlock})
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "q1" || info.FetchPatterns != 1 {
		t.Fatalf("info %+v", info)
	}
	en := lastEnable(g)
	pats := en["patterns"].([]any)
	if len(pats) != 1 || pats[0].(map[string]any)["urlPattern"] != "*/analytics/*" || pats[0].(map[string]any)["requestStage"] != "Request" {
		t.Fatalf("patterns %v", pats)
	}
	// The recorder links the block to the request entry.
	g.emit("S1", "Network.requestWillBeSent", request("NP1", "GET", "https://app.test/analytics/x", "Ping", nil))
	g.flush("S1")
	g.paused("P1", "https://app.test/analytics/x", "GET", "Ping", nil)
	a := g.answer("P1")
	var p map[string]any
	_ = a.Decode(&p)
	if a.Method != "Fetch.failRequest" || p["errorReason"] != "BlockedByClient" {
		t.Fatalf("answer %s %v", a.Method, p)
	}
	g.waitUntil("rule tag", func() bool { return g.entry("r1").Rule == "q1" })
	// A request the browser paused for another reason is continued.
	g.paused("P2", "https://app.test/other", "GET", "Script", nil)
	if a := g.answer("P2"); a.Method != "Fetch.continueRequest" {
		t.Fatalf("non-matching: %s", a.Method)
	}
	if st := g.router.Stats(); st.Blocked != 1 || st.Paused != 2 {
		t.Fatalf("stats %+v", st)
	}
	if err := g.router.RemoveRule(g.ctx, "q1"); err != nil {
		t.Fatal(err)
	}
	if g.fake.Count("Fetch.disable") != 1 {
		t.Fatalf("Fetch not disabled after the last rule: %v", g.fake.Methods())
	}
	if err := g.router.RemoveRule(g.ctx, "q1"); action.CodeOf(err) != CodeRuleNotFound {
		t.Fatalf("remove twice: %v", err)
	}
}

func TestMockTimesAndCORS(t *testing.T) {
	g := newRouterRig(t)
	_, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/api/flags", Types: []string{"fetch"}, Do: DoMock, Times: 1,
		Mock: &Mock{JSON: json.RawMessage(`{ "beta" : true }`), AllowOrigin: "https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	pats := lastEnable(g)["patterns"].([]any)
	if len(pats) != 2 { // fetch plus the preflight it needs
		t.Fatalf("patterns %v", pats)
	}
	g.paused("PF", "https://api.test/api/flags", "OPTIONS", "Preflight", map[string]any{
		"request": map[string]any{"url": "https://api.test/api/flags", "method": "OPTIONS",
			"headers": map[string]any{"Access-Control-Request-Method": "GET"}}})
	a := g.answer("PF")
	var pf map[string]any
	_ = a.Decode(&pf)
	if a.Method != "Fetch.fulfillRequest" || pf["responseCode"].(float64) != 204 {
		t.Fatalf("preflight %s %v", a.Method, pf)
	}
	// The preflight used the rule's only hit; wait for the browser's patterns to shrink (the rule
	// list empties at once, the browser is told asynchronously), then add the real test.
	if err := g.fake.WaitCount(g.ctx, "Fetch.disable", 1); err != nil {
		t.Fatalf("patterns not shrunk after the preflight: %v", g.fake.Methods())
	}
	if len(g.router.Rules()) != 0 {
		t.Fatalf("exhausted rule kept: %v", g.router.Rules())
	}

	_, err = g.router.AddRule(g.ctx, RuleSpec{URL: "**/api/flags", Types: []string{"fetch"}, Do: DoMock, Times: 1,
		Mock: &Mock{JSON: json.RawMessage(`{ "beta" : true }`), AllowOrigin: "*"}})
	if err != nil {
		t.Fatal(err)
	}
	g.paused("M1", "https://api.test/api/flags", "GET", "Fetch", nil)
	a = g.answer("M1")
	var p struct {
		ResponseCode    int    `json:"responseCode"`
		ResponseHeaders []nv   `json:"responseHeaders"`
		Body            string `json:"body"`
	}
	_ = a.Decode(&p)
	body, _ := base64.StdEncoding.DecodeString(p.Body)
	if a.Method != "Fetch.fulfillRequest" || p.ResponseCode != 200 || string(body) != `{"beta":true}` {
		t.Fatalf("mock %s %+v %s", a.Method, p, body)
	}
	hs := map[string]string{}
	for _, h := range p.ResponseHeaders {
		hs[h.Name] = h.Value
	}
	if hs["Content-Type"] != "application/json" || hs["Access-Control-Allow-Origin"] != "*" {
		t.Fatalf("headers %v", hs)
	}
	if err := g.fake.WaitCount(g.ctx, "Fetch.disable", 2); err != nil {
		t.Fatalf("patterns not shrunk after the last hit: %v", g.fake.Methods())
	}
	if len(g.router.Rules()) != 0 {
		t.Fatalf("exhausted rule kept: %v", g.router.Rules())
	}
	// The second request is not intercepted.
	g.paused("M2", "https://api.test/api/flags", "GET", "Fetch", nil)
	if a := g.answer("M2"); a.Method != "Fetch.continueRequest" {
		t.Fatalf("second: %s", a.Method)
	}
}

func TestModifyRequestAndResponse(t *testing.T) {
	g := newRouterRig(t)
	body := "x=1"
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "/echo", Do: DoModify,
		Modify: &Modify{SetHeaders: map[string]string{"X-Test": "yes"}, RemoveHeaders: []string{"x-old"}, Method: "post", PostData: &body}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "/echo", Stage: StageResponse, Do: DoModify,
		Modify: &Modify{SetResponseHeaders: map[string]string{"X-Resp": "1"}, Status: 201}}); err != nil {
		t.Fatal(err)
	}
	g.paused("Q", "https://app.test/echo", "GET", "Fetch", nil)
	a := g.answer("Q")
	var p struct {
		Method   string `json:"method"`
		PostData string `json:"postData"`
		Headers  []nv   `json:"headers"`
	}
	_ = a.Decode(&p)
	pd, _ := base64.StdEncoding.DecodeString(p.PostData)
	names := []string{}
	for _, h := range p.Headers {
		names = append(names, h.Name)
	}
	if a.Method != "Fetch.continueRequest" || p.Method != "POST" || string(pd) != "x=1" || strings.Join(names, ",") != "Accept,X-Test" {
		t.Fatalf("request modify %s %+v %v", a.Method, p, names)
	}
	g.paused("S", "https://app.test/echo", "GET", "Fetch", map[string]any{"responseStatusCode": 200,
		"responseHeaders": []any{map[string]any{"name": "Content-Type", "value": "text/plain"}}})
	a = g.answer("S")
	var rp struct {
		ResponseCode    int  `json:"responseCode"`
		ResponseHeaders []nv `json:"responseHeaders"`
	}
	_ = a.Decode(&rp)
	if a.Method != "Fetch.continueResponse" || rp.ResponseCode != 201 || len(rp.ResponseHeaders) != 2 {
		t.Fatalf("response modify %s %+v", a.Method, rp)
	}
}

func TestDelayThenContinue(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "/slow", Do: DoDelay, DelayMS: 50}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	g.paused("D", "https://app.test/slow", "GET", "Fetch", nil)
	if a := g.answer("D"); a.Method != "Fetch.continueRequest" {
		t.Fatal(a.Method)
	}
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("delay %v", d)
	}
}

func TestRuleValidationAndWarnings(t *testing.T) {
	g := newRouterRig(t)
	for _, spec := range []RuleSpec{
		{Do: "explode"}, {Do: DoMock}, {Do: DoMock, Mock: &Mock{Status: 99}}, {Do: DoMock, Mock: &Mock{JSON: json.RawMessage("{")}},
		{Do: DoMock, Mock: &Mock{Headers: map[string]string{"X": "a\r\nb"}}}, {Do: DoMock, Mock: &Mock{Headers: map[string]string{"Bad Name": "x"}}},
		{Do: DoDelay}, {Do: DoDelay, DelayMS: 70_000}, {Do: DoModify}, {Do: DoBlock, URL: "/(/"}, {Do: DoBlock, Stage: "later"},
		{Do: DoBlock, Types: []string{"pictures"}}, {Do: DoBlock, Times: -1}, {Do: DoBlock, Method: "G T"},
		{Do: DoModify, Modify: &Modify{Status: 200}}, {Do: DoModify, Stage: StageResponse, Modify: &Modify{URL: "x"}},
	} {
		if _, err := g.router.AddRule(g.ctx, spec); action.CodeOf(err) != CodeRuleInvalid {
			t.Errorf("%+v: %v", spec, err)
		}
	}
	info, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/index.html", Do: DoMock, Mock: &Mock{Body: "<html>"}})
	if err != nil || len(info.Warnings) == 0 || !strings.HasPrefix(info.Warnings[0], "STEALTH") {
		t.Fatalf("document mock warning: %+v %v", info, err)
	}
	info, _ = g.router.AddRule(g.ctx, RuleSpec{Do: DoContinue})
	if len(info.Warnings) == 0 || !strings.Contains(info.Warnings[0], "every request") {
		t.Fatalf("wildcard warning: %+v", info)
	}
	info, _ = g.router.AddRule(g.ctx, RuleSpec{URL: "/api/", Types: []string{"api"}, Do: DoMock, Mock: &Mock{Body: "{}"}})
	if len(info.Warnings) != 0 {
		t.Fatalf("api mock warned: %v", info.Warnings)
	}
	// A hit on a document mock publishes a stealth notice.
	g.paused("DOC", "https://app.test/index.html", "GET", "Document", nil)
	g.answer("DOC")
	deadline := time.Now().Add(5 * time.Second)
	for len(busData(g.bus, "network.stealth")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no stealth notice")
		}
		ctx, cancel := context.WithTimeout(g.ctx, 100*time.Millisecond)
		_, _ = g.bus.Wait(ctx, busFilterAll(), 0, 1)
		cancel()
	}
}

func TestBlockAssetsAndNewTargets(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.BlockAssets(g.ctx, []string{"image", "font"}); err != nil {
		t.Fatal(err)
	}
	pats := lastEnable(g)["patterns"].([]any)
	if len(pats) != 2 || pats[0].(map[string]any)["resourceType"] != "Font" || pats[1].(map[string]any)["resourceType"] != "Image" {
		t.Fatalf("asset patterns %v", pats)
	}
	// A target attached later gets the same patterns before Attach returns.
	s2, err := g.fake.Attach(g.ctx, g.conn, "", "S2", "iframe")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.router.Attach(g.ctx, s2, "t1"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range g.fake.Requests() {
		found = found || (r.Method == "Fetch.enable" && r.SessionID == "S2")
	}
	if !found {
		t.Fatal("new target not enabled")
	}
	if _, err := g.router.BlockAssets(g.ctx, nil); action.CodeOf(err) != CodeRuleInvalid {
		t.Fatal(err)
	}
}

func TestSetBlockedURLsFallsBackToLegacyForm(t *testing.T) {
	g := newRouterRig(t)
	g.fake.RespondError("Network.setBlockedURLs", -32602, "Invalid parameters")
	n, err := g.router.SetBlockedURLs(g.ctx, []string{"*://tracker.test/*"}, true)
	if err != nil || n < 100 {
		t.Fatalf("blocked %d %v", n, err)
	}
	var forms []string
	for _, r := range g.fake.Requests() {
		if r.Method == "Network.setBlockedURLs" {
			var p map[string]any
			_ = r.Decode(&p)
			for k := range p {
				forms = append(forms, k)
			}
		}
	}
	if strings.Join(forms, ",") != "urlPatterns,urls" {
		t.Fatalf("forms %v", forms)
	}
	if len(AdHosts()) < 50 {
		t.Fatal("ad list too short")
	}
}

func TestHandlersAndAuth(t *testing.T) {
	g := newRouterRig(t)
	var seen string
	unreg, err := g.router.Register(g.ctx, &Handler{
		Name:     "scratch",
		Patterns: []RequestPattern{{URLPattern: "https://scratch.test/*"}},
		Handle: func(ctx context.Context, p *Paused) bool {
			seen = headerValue(p.Headers, "accept")
			return p.Fulfill(ctx, 200, []Header{{Name: "Content-Type", Value: "text/html"}}, []byte("ok")) == nil
		},
		Auth: func(ctx context.Context, a *AuthChallenge) (AuthResponse, bool) {
			if a.Origin != "https://auth.test" {
				return AuthResponse{}, false
			}
			return AuthResponse{Response: "ProvideCredentials", Username: "u", Password: "p"}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if en := lastEnable(g); en["handleAuthRequests"] != true {
		t.Fatalf("auth not requested: %v", en)
	}
	g.paused("H", "https://scratch.test/x", "GET", "Document", nil)
	if a := g.answer("H"); a.Method != "Fetch.fulfillRequest" || seen != "*/*" {
		t.Fatalf("handler: %s %q", a.Method, seen)
	}
	g.emit("S1", "Fetch.authRequired", map[string]any{"requestId": "A1", "request": map[string]any{"url": "https://auth.test/"},
		"resourceType": "Document", "authChallenge": map[string]any{"source": "Server", "origin": "https://auth.test", "scheme": "basic", "realm": "r"}})
	a := g.answer("A1")
	var p struct {
		Resp struct {
			Response string `json:"response"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"authChallengeResponse"`
	}
	_ = a.Decode(&p)
	if a.Method != "Fetch.continueWithAuth" || p.Resp.Response != "ProvideCredentials" || p.Resp.Username != "u" {
		t.Fatalf("auth %s %+v", a.Method, p)
	}
	g.emit("S1", "Fetch.authRequired", map[string]any{"requestId": "A2", "request": map[string]any{"url": "https://x.test/"},
		"authChallenge": map[string]any{"origin": "https://x.test"}})
	a = g.answer("A2")
	_ = a.Decode(&p)
	if p.Resp.Response != "Default" {
		t.Fatalf("unhandled auth %+v", p)
	}
	if err := unreg(g.ctx); err != nil {
		t.Fatal(err)
	}
	if g.fake.Count("Fetch.disable") != 1 {
		t.Fatalf("not disabled after unregister: %v", g.fake.Methods())
	}
}

func TestPausedRequestNeverLeftHanging(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.Register(g.ctx, &Handler{
		Patterns: []RequestPattern{{URLPattern: "*"}},
		Handle:   func(ctx context.Context, p *Paused) bool { panic("boom") },
	}); err != nil {
		t.Fatal(err)
	}
	g.paused("X", "https://app.test/", "GET", "Document", nil)
	if a := g.answer("X"); a.Method != "Fetch.continueRequest" {
		t.Fatalf("after panic: %s", a.Method)
	}
}

func TestWildcardMatch(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"*", "anything", true}, {"https://a.test/*", "https://a.test/x/y", true}, {"https://a.test/*", "https://b.test/", false},
		{"*/api/?", "https://x/api/1", true}, {"*/api/?", "https://x/api/12", false}, {`*\*`, "a*", true}, {`*\*`, "ab", false},
		{"a*b*c", "aXbYc", true}, {"a*b*c", "aXbY", false}, {"", "x", true},
	}
	for _, c := range cases {
		if got := wildcardMatch(c.p, c.s); got != c.want {
			t.Errorf("%q ~ %q = %v", c.p, c.s, got)
		}
	}
}

// The browser-side pattern must pause everything the Go matcher can match.
func FuzzBrowserPatternCoversMatcher(f *testing.F) {
	f.Add("**/api/*", "https://app.test/api/x")
	f.Add("app.test/{a,b}/c?", "https://app.test/a/cd")
	f.Add("*.csv", "https://x.test/r.csv")
	f.Add(`a\*b`, "a*b")
	f.Add("/api/", "https://app.test/api/1")
	f.Fuzz(func(t *testing.T, pattern, u string) {
		m, err := CompileURL(pattern)
		if err != nil || m.IsRegexp() {
			return
		}
		if m.Match(u) && !wildcardMatch(m.browserPattern(), u) {
			t.Fatalf("%q matches %q but browser pattern %q does not", pattern, u, m.browserPattern())
		}
	})
}
