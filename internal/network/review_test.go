package network

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// Independent review tests: each pins a property found broken or missing in
// review, or one that already held.

// lateMasker learns its secret after construction, like a vault that gains a
// secret mid-session.
type lateMasker struct{ secret atomic.Value }

func (m *lateMasker) set(s string) { m.secret.Store(s) }
func (m *lateMasker) MaskString(s string) string {
	if v, _ := m.secret.Load().(string); v != "" {
		return strings.ReplaceAll(s, v, "[secret:LATE]")
	}
	return s
}
func (m *lateMasker) MaskBytes(b []byte) []byte { return []byte(m.MaskString(string(b))) }

// ---------------------------------------------------------------- found in review

func TestReviewUrlValuedHeadersKeepTokens(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	for _, name := range []string{"Location", "Referer", "Content-Location", "Link", "Refresh"} {
		v, _ := red.Header(name, "https://app.test/cb?access_token=SECRETTOKEN&state=1")
		if strings.Contains(v, "SECRETTOKEN") {
			t.Errorf("%s header keeps the token: %q", name, v)
		}
	}
}

func TestReviewRedirectLocationTokenReachesDetailAndHAR(t *testing.T) {
	g := newRig(t, Config{})
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", "https://app.test/login", "Document", nil))
	g.emit("S1", "Network.responseReceived", response("R1", 302, "text/html",
		map[string]any{"Location": "https://app.test/cb?access_token=SECRETTOKEN"}, nil))
	g.emit("S1", "Network.loadingFinished", finished("R1", 100.1, 10))
	g.waitUntil("done", func() bool { e, _ := g.rec.Get("r1"); return e.State == StateDone })
	d, err := g.rec.Detail(g.ctx, "r1", DetailOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d, "SECRETTOKEN") {
		t.Errorf("Detail leaks the Location token:\n%s", d)
	}
	h, _ := g.rec.BuildHAR(g.ctx, &Filter{}, HAROptions{})
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "SECRETTOKEN") {
		t.Errorf("HAR leaks the Location token (redirectURL)")
	}
}

func TestReviewFragmentRouteQueryKeepsToken(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	for _, u := range []string{
		"https://app.test/#/callback?access_token=SECRETTOKEN",
		"https://app.test/app#/auth?id_token=SECRETTOKEN&x=1",
	} {
		if got, _ := red.URL(u); strings.Contains(got, "SECRETTOKEN") {
			t.Errorf("URL %q keeps the token: %q", u, got)
		}
	}
}

func TestReviewUserinfoKeepsPassword(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	for _, u := range []string{"https://bob:SECRETPW@app.test/x", "wss://bob:SECRETPW@rt.app.test/s", "https://SECRETPW@app.test/"} {
		if got, _ := red.URL(u); strings.Contains(got, "SECRETPW") {
			t.Errorf("URL %q keeps the userinfo: %q", u, got)
		}
	}
}

func TestReviewUnparseableJSONBodyIsNotRedacted(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	deep := strings.Repeat(`{"a":`, 600) + `1` + strings.Repeat(`}`, 600)
	cases := map[string]string{
		"truncated":    `{"password":"SECRETPW","pad":"` + strings.Repeat("x", 50),
		"ndjson":       `{"a":1}` + "\n" + `{"password":"SECRETPW"}`,
		"trailing":     `{"password":"SECRETPW"} ;`,
		"bom":          "\xef\xbb\xbf" + `{"password":"SECRETPW"}`,
		"too deep":     `{"password":"SECRETPW","d":` + deep + `}`,
		"js assigned":  `{"password":"SECRETPW",}`,
		"single quote": `{'password':'SECRETPW'}`,
	}
	for name, body := range cases {
		out, _ := red.Body("application/json", "https://app.test/api", []byte(body))
		if strings.Contains(string(out), "SECRETPW") {
			t.Errorf("%s: body keeps the secret: %.80q", name, out)
		}
	}
}

func TestReviewAuthorizationKeepsFirstWord(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	for _, v := range []string{"SECRETTOKEN extra", "SECRETTOKEN; foo=bar", "k=SECRETTOKEN, other=1"} {
		if out, _ := red.Header("Authorization", v); strings.Contains(out, "SECRETTOKEN") {
			t.Errorf("Authorization %q -> %q: the first word is kept as the scheme whatever it is", v, out)
		}
	}
}

func TestReviewTextPlainFormBodyIsNotRedacted(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	// fetch(url, {method:"POST", body:"user=a&password=SECRETPW"}) is sent as text/plain.
	out, _ := red.Body("text/plain;charset=UTF-8", "https://app.test/login", []byte("user=a&password=SECRETPW"))
	if strings.Contains(string(out), "SECRETPW") {
		t.Errorf("text/plain form-shaped body keeps the secret: %q", out)
	}
}

func TestReviewClipBeforeMaskLeaksSecretPrefix(t *testing.T) {
	m := stubMasker{secret: "SUPERSECRETVALUE", name: "S"}
	g := newRig(t, Config{Masker: m, Limits: Limits{URLBytes: 30}})
	u := "https://app.test/a?q=" + m.secret // clipped inside the secret
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", u, "XHR", map[string]any{
		"request": map[string]any{"url": u, "method": "GET", "headers": map[string]any{}}}))
	g.flush("S1")
	got := g.entry("r1").URL
	if strings.Contains(got, "SUPERSE") {
		t.Errorf("a prefix of the secret survives clipping: %q", got)
	}
}

func TestReviewQSearchSeesSecretsAddedAfterCapture(t *testing.T) {
	m := &lateMasker{}
	r := New(Config{Masker: m})
	defer r.Close()
	addEntry(r, func(e *Entry) {
		ref, _ := r.storeBody(nil, nil, []byte(`{"note":"hunter2-late"}`), "application/json", "https://app.test/a", false)
		e.RespBody = &ref
	})
	m.set("hunter2-late") // the vault learns it now; output is masked from here on
	f := &Filter{Q: "hunter2-late"}
	if res := r.List(f); res.Total != 0 {
		t.Errorf("q= matched a body on a value the Masker hides: an agent can probe secrets (%d hits)", res.Total)
	}
}

func TestReviewSecondTargetRedirectCreatesExtraHop(t *testing.T) {
	g := newRig(t, Config{})
	g.attach("S2", "iframe", "t1")
	first := request("F1", "GET", "https://idp.test/a", "Document", map[string]any{"frameId": "FRAME-2"})
	next := request("F1", "GET", "https://idp.test/b", "Document", map[string]any{"frameId": "FRAME-2",
		"redirectResponse": response("F1", 302, "text/html", map[string]any{"Location": "/b"}, nil)["response"]})
	for _, s := range []target.SessionID{"S1", "S2"} {
		g.emit(s, "Network.requestWillBeSent", first)
		g.flush(s)
	}
	for _, s := range []target.SessionID{"S1", "S2"} { // both targets report the same redirect hop
		g.emit(s, "Network.requestWillBeSent", next)
		g.flush(s)
	}
	if res := g.rec.List(&Filter{}); res.Total != 2 {
		t.Errorf("one redirect reported by two targets gives %d entries, want 2", res.Total)
	}
}

func TestReviewPreflightWildcardHeadersWithCredentials(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/api/x", Types: []string{"fetch"}, Do: DoMock,
		Mock: &Mock{JSON: json.RawMessage(`{}`), AllowOrigin: "https://app.test"}}); err != nil {
		t.Fatal(err)
	}
	g.paused("PF", "https://api.test/api/x", "OPTIONS", "Preflight", map[string]any{
		"request": map[string]any{"url": "https://api.test/api/x", "method": "OPTIONS",
			"headers": map[string]any{"Access-Control-Request-Method": "POST",
				"Access-Control-Request-Headers": "content-type,authorization"}}})
	var p struct {
		ResponseHeaders []nv `json:"responseHeaders"`
	}
	_ = g.answer("PF").Decode(&p)
	hs := map[string]string{}
	for _, h := range p.ResponseHeaders {
		hs[h.Name] = h.Value
	}
	if hs["Access-Control-Allow-Credentials"] == "true" && hs["Access-Control-Allow-Headers"] == "*" {
		t.Errorf("credentialed preflight answers Allow-Headers: * (a literal there); echo the requested headers: %v", hs)
	}
}

func TestReviewRouterCloseLeavesFetchEnabled(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/x", Do: DoBlock}); err != nil {
		t.Fatal(err)
	}
	g.router.Close()
	if n := g.fake.Count("Fetch.disable"); n == 0 {
		t.Errorf("Router.Close left Fetch enabled with patterns; later matching requests pause with nobody to answer (methods %v)", g.fake.Methods())
	}
}

func TestReviewRouterCloseBlocksOnDelayedRequests(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/slow", Do: DoDelay, DelayMS: 4000}); err != nil {
		t.Fatal(err)
	}
	g.paused("D1", "https://app.test/slow", "GET", "Fetch", nil)
	g.flush("S1")
	start := time.Now()
	g.router.Close()
	if d := time.Since(start); d > time.Second {
		t.Errorf("Close waited %v for a delayed request; the handler context ignores Close, so session teardown stalls up to PausedTimeout", d)
	}
}

func TestReviewAttachRacesClose(t *testing.T) {
	// Meaningful under -race: handler removal funcs are published under the lock Close reads them with.
	g := newRig(t, Config{})
	for i := 0; i < 40; i++ {
		rec := New(Config{})
		sid := target.SessionID(fmt.Sprintf("X%d", i))
		s, err := g.fake.Attach(g.ctx, g.conn, "", sid, "page")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = rec.Attach(g.ctx, s, "t1") }()
		go func() { defer wg.Done(); rec.Close() }()
		wg.Wait()
		rec.Close()
	}
}

// ---------------------------------------------------------------- properties that hold

func TestReviewRedactionVariants(t *testing.T) {
	red := NewRedactor(RedactRules{}, nil)
	hdr := func(name, val string) string { v, _ := red.Header(name, val); return v }
	for _, name := range []string{"AUTHORIZATION", "Authorization", "aUtHoRiZaTiOn", "Proxy-Authorization", "X-API-KEY", "X-Csrf-Token"} {
		if v := hdr(name, "Bearer SECRETTOKEN"); strings.Contains(v, "SECRETTOKEN") {
			t.Errorf("%s: %q", name, v)
		}
	}
	if v := hdr("Cookie", "a=SECRETONE; b=SECRETTWO;c=SECRETTHREE"); strings.Contains(v, "SECRET") || !strings.Contains(v, "a=") || !strings.Contains(v, "c=") {
		t.Errorf("cookie: %q", v)
	}
	if v := hdr("Set-Cookie", "a=SECRETONE; Path=/\nb=SECRETTWO; HttpOnly"); strings.Contains(v, "SECRET") || !strings.Contains(v, "HttpOnly") {
		t.Errorf("set-cookie: %q", v)
	}
	if v := hdr("Authorization", "Bearer a\nBearer SECRETTOKEN"); strings.Contains(v, "SECRETTOKEN") {
		t.Errorf("duplicate authorization: %q", v)
	}
	if v := hdr("Authorization", "SECRETTOKEN"); strings.Contains(v, "SECRETTOKEN") {
		t.Errorf("scheme-less authorization: %q", v)
	}
	url := func(u string) string { v, _ := red.URL(u); return v }
	for _, u := range []string{
		"https://app.test/a?Token=SECRETTOKEN",
		"https://app.test/a?pass%77ord=SECRETTOKEN",
		"https://app.test/a?x=1&&access_token=SECRETTOKEN#frag",
		"https://app.test/a#access_token=SECRETTOKEN&state=1",
		"https://app.test/a?X-Amz-Signature=SECRETTOKEN",
		"https://app.test/oauth/callback?code=SECRETTOKEN",
		"https://app.test/a?%ZZ=1&token=SECRETTOKEN",
	} {
		if v := url(u); strings.Contains(v, "SECRETTOKEN") {
			t.Errorf("%q -> %q", u, v)
		}
	}
	if v := url("https://app.test/search?code=PUBLIC"); !strings.Contains(v, "PUBLIC") {
		t.Errorf("code redacted off auth path: %q", v)
	}
	body := func(ct, u, b string) string { out, _ := red.Body(ct, u, []byte(b)); return string(out) }
	for _, b := range []string{
		`{"a":{"b":[{"PassWord":"SECRETPW"}]}}`,
		`{"password":"SECRETPW"}`,
		`{"password":{"nested":["SECRETPW"]},"n":1e999999999999999999999}`,
		`{"token":"SECRETPW"}`,
		"{\"password\":\"SECRETPW\",\"x\":\"\xff\xfe\"}",
	} {
		if out := body("application/json; charset=utf-8", "https://app.test/api", b); strings.Contains(out, "SECRETPW") {
			t.Errorf("json %q -> %q", b, out)
		}
	}
	if out := body("application/vnd.api+json", "", `{"client_secret":"SECRETPW"}`); strings.Contains(out, "SECRETPW") {
		t.Errorf("+json: %q", out)
	}
	if out := body("application/x-www-form-urlencoded", "", "user=a&PASSWORD=SECRETPW&pw%64=SECRETPW"); strings.Contains(out, "SECRETPW") {
		t.Errorf("form: %q", out)
	}
	mp := "--B\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nSECRETPW\r\n--B\r\nContent-Disposition: form-data; name=\"u\"\r\n\r\nbob\r\n--B--\r\n"
	if out := body(`multipart/form-data; boundary=B`, "", mp); strings.Contains(out, "SECRETPW") || !strings.Contains(out, "bob") {
		t.Errorf("multipart: %q", out)
	}
	// Numbers survive byte for byte; depth just under the cap still redacts.
	nested := strings.Repeat(`[`, 400) + `{"password":"SECRETPW","big":123456789012345678901234567890}` + strings.Repeat(`]`, 400)
	out := body("application/json", "", nested)
	if strings.Contains(out, "SECRETPW") || !strings.Contains(out, "123456789012345678901234567890") {
		t.Errorf("deep json: %.60s", out)
	}
}

func TestReviewMaskerAppliesOnEveryOutputPath(t *testing.T) {
	m := &lateMasker{}
	dir := t.TempDir()
	exp := filepath.Join(dir, "exports")
	g := newRig(t, Config{Masker: m, ExportDir: exp})
	g.fake.Handle("Network.getResponseBody", fakeBody(`{"echo":"LATESECRET"}`))
	u := "https://app.test/a"
	g.emit("S1", "Network.requestWillBeSent", request("R1", "POST", u, "XHR", map[string]any{
		"request": map[string]any{"url": u, "method": "POST", "headers": map[string]any{"Content-Type": "text/plain"},
			"hasPostData": true, "postDataEntries": []map[string]any{{"bytes": base64.StdEncoding.EncodeToString([]byte("LATESECRET"))}}}}))
	g.emit("S1", "Network.responseReceived", response("R1", 200, "application/json", map[string]any{"X-Echo": "LATESECRET"}, nil))
	g.emit("S1", "Network.loadingFinished", finished("R1", 100.1, 10))
	g.waitUntil("body", func() bool { e, _ := g.rec.Get("r1"); return e.RespBody != nil && e.RespBody.State == BodyStored })
	g.emit("S1", "Network.webSocketCreated", map[string]any{"requestId": "W1", "url": "wss://rt.test/s"})
	g.emit("S1", "Network.webSocketFrameSent", map[string]any{"requestId": "W1", "timestamp": 1.0,
		"response": map[string]any{"opcode": 1, "mask": true, "payloadData": "hello LATESECRET"}})
	g.flush("S1")
	m.set("LATESECRET")

	var all strings.Builder
	d, err := g.rec.Detail(g.ctx, "r1", DetailOptions{Body: "both", Headers: "all"})
	if err != nil {
		t.Fatal(err)
	}
	all.WriteString(d)
	e, _ := g.rec.Get("r1")
	raw, _ := json.Marshal(e)
	all.Write(raw)
	raw, _ = json.Marshal(g.rec.List(&Filter{}))
	all.Write(raw)
	ms, _, _, _ := g.rec.Messages("r2", 0, 10)
	raw, _ = json.Marshal(ms)
	all.Write(raw)
	h, _ := g.rec.BuildHAR(g.ctx, &Filter{}, HAROptions{})
	raw, _ = json.Marshal(h)
	all.Write(raw)
	res, err := g.rec.ExportHAR(g.ctx, &Filter{}, HAROptions{})
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.ReadFile(res.Path)
	all.Write(f)
	saved, err := g.rec.SaveBody(g.ctx, "r1", filepath.Join(exp, "body.bin"))
	if err != nil {
		t.Fatal(err)
	}
	f, _ = os.ReadFile(saved.Path)
	all.Write(f)
	if strings.Contains(all.String(), "LATESECRET") {
		i := strings.Index(all.String(), "LATESECRET")
		t.Fatalf("late secret reached an output path: ...%s...", all.String()[max(0, i-60):min(len(all.String()), i+40)])
	}
	if !strings.Contains(all.String(), "[secret:LATE]") {
		t.Fatal("masker never applied")
	}
}

func TestReviewSaveBodyFileModesAndNoTempLeft(t *testing.T) {
	dir := t.TempDir()
	exp := filepath.Join(dir, "exports")
	g := newRig(t, Config{ExportDir: exp})
	g.fake.Handle("Network.getResponseBody", fakeBody("hello"))
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", "https://app.test/a", "XHR", nil))
	g.emit("S1", "Network.responseReceived", response("R1", 200, "text/plain", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("R1", 100.1, 5))
	g.waitUntil("body", func() bool { e, _ := g.rec.Get("r1"); return e.RespBody != nil && e.RespBody.State == BodyStored })
	p := filepath.Join(exp, "a.txt")
	if err := os.MkdirAll(exp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rec.SaveBody(g.ctx, "r1", p); err != nil {
		t.Fatal(err)
	}
	if m := permtest.Perm(t, p); m != 0o600 {
		t.Errorf("mode %v", m)
	}
	ents, _ := os.ReadDir(exp)
	if len(ents) != 1 {
		t.Errorf("stray files: %v", ents)
	}
	// A dangling or live symlink at the final component is refused, not followed.
	victim := filepath.Join(dir, "victim")
	if err := os.Symlink(victim, filepath.Join(exp, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rec.SaveBody(g.ctx, "r1", filepath.Join(exp, "dangling")); action.CodeOf(err) != CodePathNotAllowed {
		t.Errorf("dangling link: %v", err)
	}
	if _, err := os.Lstat(victim); err == nil {
		t.Error("victim created through a link")
	}
	// A missing id and a bad part are errors, not panics.
	if _, err := g.rec.SaveBody(g.ctx, "r999", filepath.Join(exp, "b")); err == nil {
		t.Error("unknown id accepted")
	}
}

func TestReviewOrphansAndWaitersStayBounded(t *testing.T) {
	g := newRig(t, Config{Limits: Limits{MaxWaiters: 2}})
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("O%d", i)
		g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": id, "headers": map[string]any{"A": "b"}})
		g.emit("S1", "Network.responseReceivedExtraInfo", map[string]any{"requestId": id, "headers": map[string]any{"A": "b"}, "statusCode": 200})
	}
	g.flush("S1")
	g.rec.mu.Lock()
	n, order := len(g.rec.orphans.m), len(g.rec.orphans.order)
	g.rec.mu.Unlock()
	if n > 1024 || order > 4*1024+1 {
		t.Errorf("orphans %d order %d", n, order)
	}
	ctx, cancel := context.WithCancel(g.ctx)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = g.rec.Wait(ctx, &Filter{After: g.rec.Head()}) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.rec.mu.Lock()
		w := len(g.rec.waiters)
		g.rec.mu.Unlock()
		if w == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiters never registered")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := g.rec.Wait(ctx, &Filter{}); action.CodeOf(err) != CodeTooManyWaiters {
		t.Errorf("third waiter: %v", err)
	}
	cancel()
	wg.Wait()
	g.rec.mu.Lock()
	defer g.rec.mu.Unlock()
	if len(g.rec.waiters) != 0 {
		t.Errorf("waiters leaked: %d", len(g.rec.waiters))
	}
}

func TestReviewCloseReleasesWaitersAndGoroutines(t *testing.T) {
	g := newRig(t, Config{})
	done := make(chan error, 1)
	go func() { _, err := g.rec.Wait(context.Background(), &Filter{After: g.rec.Head()}); done <- err }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		g.rec.mu.Lock()
		w := len(g.rec.waiters)
		g.rec.mu.Unlock()
		if w == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter never registered")
		}
	}
	g.rec.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("wait after close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not release a waiter")
	}
}

func TestReviewRouterAnswersExactlyOnceOnErrorAndClose(t *testing.T) {
	g := newRouterRig(t)
	g.fake.RespondError("Fetch.failRequest", -32000, "boom")
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/blocked", Do: DoBlock}); err != nil {
		t.Fatal(err)
	}
	g.paused("E1", "https://app.test/blocked", "GET", "Fetch", nil)
	g.answer("E1")
	if err := g.fake.WaitCount(g.ctx, "Fetch.continueRequest", 1); err != nil {
		t.Fatalf("no continue after a rejected answer: %v", g.fake.Methods())
	}
	// A delayed request is still answered, once, when the router closes.
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/slow", Do: DoDelay, DelayMS: 50}); err != nil {
		t.Fatal(err)
	}
	g.paused("D1", "https://app.test/slow", "GET", "Fetch", nil)
	g.flush("S1")
	g.router.Close()
	n := 0
	for _, r := range g.fake.Requests() {
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = r.Decode(&p)
		if strings.HasPrefix(r.Method, "Fetch.") && r.Method != "Fetch.enable" && r.Method != "Fetch.disable" && p.RequestID == "D1" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("D1 answered %d times; requests %v", n, g.fake.Methods())
	}
}

func TestReviewRulePatternUnionCoversEveryRule(t *testing.T) {
	g := newRouterRig(t)
	specs := []RuleSpec{
		{URL: "**/a/**", Do: DoBlock},
		{URL: "https://x.test/*.js", Types: []string{"script"}, Do: DoBlock},
		{URL: "/regex/", Do: DoBlock},
		{Types: []string{"image", "font"}, Do: DoBlock},
		{URL: "plain", Do: DoDelay, DelayMS: 1, Stage: StageResponse},
	}
	for _, s := range specs {
		if _, err := g.router.AddRule(g.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	pats := lastEnable(g)["patterns"].([]any)
	have := map[string]bool{}
	for _, p := range pats {
		m := p.(map[string]any)
		rt, _ := m["resourceType"].(string)
		have[fmt.Sprintf("%v|%s|%v", m["urlPattern"], rt, m["requestStage"])] = true
	}
	for _, want := range []string{"*|Image|Request", "*|Font|Request", "*https://x.test/*.js|Script|Request", "*plain*||Response", "*||Request"} {
		if !have[want] {
			t.Errorf("no browser pattern %q in %v", want, have)
		}
	}
	if err := g.router.RemoveRule(g.ctx, "all"); err != nil {
		t.Fatal(err)
	}
	if g.fake.Count("Fetch.disable") == 0 {
		t.Error("Fetch left enabled with no rules")
	}
}

func TestReviewBannedMethodsNeverSpelled(t *testing.T) {
	for _, f := range []string{"capture.go", "intercept.go", "bodies.go", "recorder.go", "console/console.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{`"Runtime.enable"`, `"Console.enable"`, `"Debugger.enable"`, `"Network.setCacheDisabled"`, `"Network.setAttachDebugStack"`, `"Runtime.addBinding"`} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s spells %s", f, bad)
			}
		}
	}
}

var _ = cdptest.Echo
