package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/hitl/live"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// fakeBackend is a service with one session and no browser.
type fakeBackend struct {
	v *vault.Vault

	mu       sync.Mutex
	provided []string // values handed to ProvideSecret
	paused   *session.PauseInfo
}

func (f *fakeBackend) Tab(string, string) (*cdp.Session, string, error) {
	return nil, "", errors.New("no browser in this test")
}
func (f *fakeBackend) Tabs(string) ([]live.TabInfo, error) {
	return []live.TabInfo{{ID: "t1", URL: "https://app.test/?k=SECRETVALUE", Title: "App", Active: true}}, nil
}
func (f *fakeBackend) Paused(string) (session.PauseInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused == nil {
		return session.PauseInfo{}, false
	}
	return *f.paused, true
}
func (f *fakeBackend) Changed(id string) (<-chan struct{}, <-chan struct{}, bool) {
	return make(chan struct{}), make(chan struct{}), id == "s_1"
}
func (f *fakeBackend) Take(context.Context, string) (session.PauseInfo, error) {
	return session.PauseInfo{}, nil
}
func (f *fakeBackend) Release(string, string) {}
func (f *fakeBackend) Handback(context.Context, string) (session.PauseInfo, error) {
	return session.PauseInfo{}, nil
}
func (f *fakeBackend) Sessions() []session.Info {
	return []session.Info{{ID: "s_1", Name: "work", State: session.StateReady, Engine: "chrome",
		URL: "https://app.test/?k=SECRETVALUE"}}
}
func (f *fakeBackend) Pause(_ context.Context, id, reason string, private bool) (session.PauseInfo, error) {
	p := session.PauseInfo{ID: "p_1", By: session.PauseByOperator, Kind: session.PauseManual, Reason: reason, Private: private}
	f.mu.Lock()
	f.paused = &p
	f.mu.Unlock()
	return p, nil
}
func (f *fakeBackend) Resume(context.Context, string) (session.PauseInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused == nil {
		return session.PauseInfo{}, action.New("SESSION_NOT_PAUSED", "the session is not paused", "")
	}
	p := *f.paused
	f.paused = nil
	return p, nil
}
func (f *fakeBackend) Events(id string, since uint64, limit int) ([]events.Event, uint64) {
	if since >= 3 {
		return nil, since
	}
	var out []events.Event
	for i := since + 1; i <= 3; i++ {
		out = append(out, events.Event{Seq: i, Session: id, Type: "tab.navigated", Data: json.RawMessage(`{"n":1}`)})
	}
	return out, 3
}
func (f *fakeBackend) SecretRequests() []runtime.SecretRequest {
	return []runtime.SecretRequest{{ID: "sr_1", Name: "shop_password", Session: "work", SessionID: "s_1",
		Purpose: "sign in", Sites: []string{"shop.test"}}}
}
func (f *fakeBackend) ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error) {
	if id != "sr_1" {
		return runtime.SecretRequest{}, "", action.New("SECRET_REQUEST_NOT_FOUND", "there is no such request", "")
	}
	f.mu.Lock()
	f.provided = append(f.provided, string(value))
	f.mu.Unlock()
	return runtime.SecretRequest{ID: id, Name: "shop_password", Sites: []string{"shop.test"}}, "vault", nil
}
func (f *fakeBackend) Vault() (Vault, error) {
	if f.v == nil {
		return nil, nil
	}
	return f.v, nil
}
func (f *fakeBackend) SecretsSource() string { return "vault" }
func (f *fakeBackend) Thumbnail(context.Context, string) ([]byte, error) {
	return []byte("\xff\xd8thumb"), nil
}
func (f *fakeBackend) Mask(s string) string { return strings.ReplaceAll(s, "SECRETVALUE", "********") }

func testVault(t *testing.T) *vault.Vault {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	v, err := vault.Open(filepath.Join(t.TempDir(), "vault"), vault.Options{
		Sources: []vault.KeySource{vault.NewStaticKeySource("test", key)}, Create: true, Scratch: true,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

type env struct {
	t      *testing.T
	h      *Handler
	be     *fakeBackend
	srv    *httptest.Server
	origin string
}

func newEnv(t *testing.T, withVault bool) *env {
	t.Helper()
	be := &fakeBackend{}
	if withVault {
		be.v = testVault(t)
	}
	h := New(Options{Backend: be, Version: "test"})
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	return &env{t: t, h: h, be: be, srv: srv, origin: srv.URL}
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// signIn spends a fresh code and returns the cookie.
func (e *env) signIn() *http.Cookie {
	e.t.Helper()
	path, _ := e.h.NewLogin("")
	res, err := noRedirect().Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	for _, c := range res.Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	e.t.Fatalf("no cookie from sign-in: %d", res.StatusCode)
	return nil
}

type answer struct {
	status int
	body   string
	data   map[string]any
	code   string
}

// do sends a request; with ui set it carries what the dashboard page sends.
func (e *env) do(method, path, body string, c *http.Cookie, ui bool, hdr map[string]string) answer {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c != nil {
		req.AddCookie(c)
	}
	if ui {
		req.Header.Set("Origin", e.origin)
		req.Header.Set(UIHeader, "1")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := noRedirect().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	a := answer{status: res.StatusCode, body: string(b)}
	var env struct {
		Data  map[string]any `json:"data"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &env) == nil {
		a.data, a.code = env.Data, env.Error.Code
	}
	return a
}

func TestSignInCodeIsSingleUseAndExpires(t *testing.T) {
	e := newEnv(t, false)
	path, ttl := e.h.NewLogin("s_1")
	if ttl != CodeTTL || !strings.HasPrefix(path, "/ui/login?code=") {
		t.Fatalf("login %q %v", path, ttl)
	}
	// A link followed from another site does not sign in, and does not spend the code.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Fatalf("cross-site sign-in: %d %v", res.StatusCode, res.Cookies())
	}

	res, err = noRedirect().Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/#/s/s_1" {
		t.Fatalf("sign-in: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	var c *http.Cookie
	for _, k := range res.Cookies() {
		if k.Name == CookieName {
			c = k
		}
	}
	if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui" || len(c.Value) < 40 {
		t.Fatalf("cookie %+v", c)
	}
	if a := e.do("GET", "/ui/api/me", "", c, false, nil); a.status != 200 || a.data["signed_in"] != true {
		t.Fatalf("me: %d %s", a.status, a.body)
	}

	res, err = noRedirect().Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || len(res.Cookies()) != 0 {
		t.Fatalf("second use: %d", res.StatusCode)
	}

	// Expired codes are refused.
	path, _ = e.h.NewLogin("")
	e.h.auth.mu.Lock()
	e.h.auth.now = func() time.Time { return time.Now().Add(CodeTTL + time.Second) }
	e.h.auth.mu.Unlock()
	res, err = noRedirect().Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired code: %d", res.StatusCode)
	}
	if a := e.do("GET", "/ui/login?code=made-up", "", nil, false, nil); a.status != http.StatusUnauthorized {
		t.Fatalf("made-up code: %d", a.status)
	}
}

func TestSignOut(t *testing.T) {
	e := newEnv(t, false)
	c1, c2 := e.signIn(), e.signIn()
	if a := e.do("POST", "/ui/api/logout", "", c1, true, nil); a.status != 200 {
		t.Fatalf("logout %d %s", a.status, a.body)
	}
	if a := e.do("GET", "/ui/api/me", "", c1, false, nil); a.status != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", a.status)
	}
	if a := e.do("GET", "/ui/api/me", "", c2, false, nil); a.status != 200 {
		t.Fatalf("the other browser: %d", a.status)
	}
	if n := e.h.SignOutAll(); n != 1 {
		t.Fatalf("signed out %d", n)
	}
	if a := e.do("GET", "/ui/api/me", "", c2, false, nil); a.status != http.StatusUnauthorized {
		t.Fatalf("after sign-out-all: %d", a.status)
	}
}

func TestAPIGuards(t *testing.T) {
	e := newEnv(t, false)
	c := e.signIn()
	for _, tc := range []struct {
		name   string
		method string
		path   string
		cookie *http.Cookie
		ui     bool
		hdr    map[string]string
		status int
		code   string
	}{
		{"no cookie", "GET", "/ui/api/sessions", nil, false, nil, 401, "SIGNED_OUT"},
		{"made-up cookie", "GET", "/ui/api/sessions", &http.Cookie{Name: CookieName, Value: "x"}, false, nil, 401, "SIGNED_OUT"},
		{"agent bearer token", "GET", "/ui/api/sessions", nil, false, map[string]string{"Authorization": "Bearer agent-token"}, 403, "DASHBOARD_NO_TOKENS"},
		{"bearer token with a cookie", "GET", "/ui/api/sessions", c, true, map[string]string{"Authorization": "Bearer operator-token"}, 403, "DASHBOARD_NO_TOKENS"},
		{"cross-site read", "GET", "/ui/api/sessions", c, false, map[string]string{"Sec-Fetch-Site": "cross-site"}, 403, "FORBIDDEN_ORIGIN"},
		{"foreign origin read", "GET", "/ui/api/sessions", c, false, map[string]string{"Origin": "http://evil.test"}, 403, "FORBIDDEN_ORIGIN"},
		{"mutation without the UI header", "POST", "/ui/api/sessions/s_1/pause", c, false, map[string]string{"Origin": e.origin}, 403, "FORBIDDEN_ORIGIN"},
		{"mutation without an origin", "POST", "/ui/api/sessions/s_1/pause", c, false, map[string]string{UIHeader: "1"}, 403, "FORBIDDEN_ORIGIN"},
		{"mutation from another origin", "POST", "/ui/api/sessions/s_1/pause", c, true, map[string]string{"Origin": "http://localhost:1"}, 403, "FORBIDDEN_ORIGIN"},
		{"same-site but not same-origin", "POST", "/ui/api/sessions/s_1/pause", c, true, map[string]string{"Sec-Fetch-Site": "same-site"}, 403, "FORBIDDEN_ORIGIN"},
		{"reads from the dashboard", "GET", "/ui/api/sessions", c, true, nil, 200, ""},
		{"plain reads with the cookie", "GET", "/ui/api/sessions", c, false, nil, 200, ""},
		{"unknown route", "GET", "/ui/api/nope", c, true, nil, 404, ""},
	} {
		a := e.do(tc.method, tc.path, "", tc.cookie, tc.ui, tc.hdr)
		if a.status != tc.status || (tc.code != "" && a.code != tc.code) {
			t.Errorf("%s: %d %s", tc.name, a.status, a.body)
		}
	}
	if e.be.paused != nil {
		t.Fatal("a refused request paused the session")
	}
}

func TestOnlyLoopbackUnlessAllowed(t *testing.T) {
	for _, allow := range []bool{false, true} {
		h := New(Options{Backend: &fakeBackend{}, AllowRemote: allow})
		req := httptest.NewRequest(http.MethodGet, "/ui/api/me", nil)
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.ParseIP("192.168.1.5"), Port: 9}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusForbidden
		if allow {
			want = http.StatusUnauthorized // through to the cookie check
		}
		if rec.Code != want {
			t.Errorf("allow_remote=%v: %d %s", allow, rec.Code, rec.Body)
		}
		h.Close()
	}
}

func TestSessionsAndPauses(t *testing.T) {
	e := newEnv(t, false)
	c := e.signIn()
	a := e.do("GET", "/ui/api/sessions", "", c, true, nil)
	if a.status != 200 || strings.Contains(a.body, "SECRETVALUE") || !strings.Contains(a.body, `"secret_requests":1`) {
		t.Fatalf("sessions: %s", a.body)
	}
	a = e.do("GET", "/ui/api/sessions/work", "", c, true, nil)
	if a.status != 200 || strings.Contains(a.body, "SECRETVALUE") || !strings.Contains(a.body, "shop_password") {
		t.Fatalf("session: %s", a.body)
	}
	if a = e.do("GET", "/ui/api/sessions/nope", "", c, true, nil); a.status != 404 {
		t.Fatalf("unknown session: %d", a.status)
	}
	if a = e.do("POST", "/ui/api/sessions/s_1/resume", "{}", c, true, nil); a.status != http.StatusConflict {
		t.Fatalf("resume unpaused: %d %s", a.status, a.body)
	}
	if a = e.do("POST", "/ui/api/sessions/s_1/pause", `{"reason":"look","private":true}`, c, true, nil); a.status != 200 {
		t.Fatalf("pause: %d %s", a.status, a.body)
	}
	if p, _ := e.be.Paused("s_1"); p.Reason != "look" || !p.Private {
		t.Fatalf("pause %+v", p)
	}
	if a = e.do("POST", "/ui/api/sessions/s_1/pause", `{"bogus":1}`, c, true, nil); a.status != 400 {
		t.Fatalf("unknown field: %d", a.status)
	}
	if a = e.do("POST", "/ui/api/sessions/s_1/resume", "", c, true, nil); a.status != 200 {
		t.Fatalf("resume: %d %s", a.status, a.body)
	}
	a = e.do("GET", "/ui/api/sessions/s_1/events", "", c, true, nil)
	if a.status != 200 || len(a.data["events"].([]any)) != 3 || a.data["next"].(float64) != 3 {
		t.Fatalf("events: %s", a.body)
	}
	a = e.do("GET", "/ui/api/sessions/s_1/events?since=3", "", c, true, nil)
	if a.status != 200 || len(a.data["events"].([]any)) != 0 {
		t.Fatalf("events since: %s", a.body)
	}
	a = e.do("GET", "/ui/api/sessions/s_1/thumb", "", c, true, nil)
	if a.status != 200 || a.body != "\xff\xd8thumb" {
		t.Fatalf("thumb: %d", a.status)
	}
}

func TestProvideNeverEchoesTheValue(t *testing.T) {
	e := newEnv(t, false)
	c := e.signIn()
	const value = "correct-horse-battery-staple"
	a := e.do("POST", "/ui/api/secret-requests/sr_1", `{"value":"`+value+`","domains":[" shop.test "]}`, c, true, nil)
	if a.status != 200 || strings.Contains(a.body, value) || a.data["name"] != "shop_password" {
		t.Fatalf("provide: %d %s", a.status, a.body)
	}
	if len(e.be.provided) != 1 || e.be.provided[0] != value {
		t.Fatalf("provided %q", e.be.provided)
	}
	if a = e.do("POST", "/ui/api/secret-requests/sr_1", `{"value":""}`, c, true, nil); a.status != 400 {
		t.Fatalf("empty value: %d", a.status)
	}
	if a = e.do("POST", "/ui/api/secret-requests/sr_9", `{"value":"x"}`, c, true, nil); a.status != 404 || strings.Contains(a.body, `"x"`) {
		t.Fatalf("unknown request: %d %s", a.status, a.body)
	}
	// Without the UI header a page elsewhere cannot answer a request, even with the cookie.
	if a = e.do("POST", "/ui/api/secret-requests/sr_1", `{"value":"y"}`, c, false, nil); a.status != 403 {
		t.Fatalf("no UI header: %d", a.status)
	}
	if len(e.be.provided) != 1 {
		t.Fatal("a refused request provided a value")
	}
}

func TestVaultHasNoWayToReveal(t *testing.T) {
	e := newEnv(t, true)
	c := e.signIn()
	const value = "s3cr3t-value-for-the-vault"
	if a := e.do("PUT", "/ui/api/vault/shop_password", `{"value":"`+value+`"}`, c, true, nil); a.status != 400 || a.code != string(vault.CodeScopeInvalid) {
		t.Fatalf("new secret without sites: %d %s", a.status, a.body)
	}
	a := e.do("PUT", "/ui/api/vault/shop_password", `{"value":"`+value+`","kind":"password","domains":["shop.test"]}`, c, true, nil)
	if a.status != 200 || a.data["created"] != true || strings.Contains(a.body, value) {
		t.Fatalf("add: %d %s", a.status, a.body)
	}
	a = e.do("GET", "/ui/api/vault", "", c, true, nil)
	if a.status != 200 || strings.Contains(a.body, value) || !strings.Contains(a.body, "SHOP_PASSWORD") {
		t.Fatalf("list: %s", a.body)
	}
	for _, p := range []string{"/ui/api/vault/shop_password", "/ui/api/vault/shop_password/value", "/ui/api/vault/shop_password?reveal=1"} {
		if a := e.do("GET", p, "", c, true, nil); a.status == 200 || strings.Contains(a.body, value) {
			t.Fatalf("GET %s: %d %s", p, a.status, a.body)
		}
	}
	// Scope only, then a kind change without a value is refused.
	a = e.do("PUT", "/ui/api/vault/shop_password", `{"domains":["shop.test","*.shop.test"],"note":"main"}`, c, true, nil)
	if a.status != 200 || a.data["created"] != false || !strings.Contains(a.body, "*.shop.test") {
		t.Fatalf("scope: %d %s", a.status, a.body)
	}
	if a = e.do("PUT", "/ui/api/vault/shop_password", `{"kind":"note"}`, c, true, nil); a.status != 400 {
		t.Fatalf("kind without value: %d", a.status)
	}
	// A new value keeps the sites.
	if a = e.do("PUT", "/ui/api/vault/shop_password", `{"value":"rotated-value-1"}`, c, true, nil); a.status != 200 || a.data["created"] != false {
		t.Fatalf("rotate: %d %s", a.status, a.body)
	}
	if a = e.do("DELETE", "/ui/api/vault/shop_password", "", c, true, nil); a.status != 200 {
		t.Fatalf("delete: %d %s", a.status, a.body)
	}
	if a = e.do("DELETE", "/ui/api/vault/shop_password", "", c, true, nil); a.status != 404 {
		t.Fatalf("delete again: %d %s", a.status, a.body)
	}
	if a = e.do("DELETE", "/ui/api/vault/other", "", c, false, nil); a.status != 403 {
		t.Fatalf("delete without the UI header: %d", a.status)
	}
}

func TestNoVault(t *testing.T) {
	e := newEnv(t, false)
	c := e.signIn()
	a := e.do("GET", "/ui/api/vault", "", c, true, nil)
	if a.status != 200 || a.data["unavailable"] == nil {
		t.Fatalf("list: %s", a.body)
	}
	if a = e.do("PUT", "/ui/api/vault/x", `{"value":"v","domains":["a.test"]}`, c, true, nil); a.status != 503 || a.code != CodeVaultUnavailable {
		t.Fatalf("put: %d %s", a.status, a.body)
	}
}

func liveURL(e *env, id string) string {
	return "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/ui/ws/sessions/" + url.PathEscape(id) + "/live"
}

func dialLive(e *env, id string, hdr http.Header) (*wsock.Conn, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, res, err := wsock.Dial(ctx, liveURL(e, id), hdr)
	if err != nil {
		if res == nil {
			e.t.Fatal(err)
		}
		return nil, res.StatusCode
	}
	e.t.Cleanup(c.Close)
	return c, http.StatusSwitchingProtocols
}

func TestLiveViewGuards(t *testing.T) {
	e := newEnv(t, false)
	c := e.signIn()
	cookie := c.Name + "=" + c.Value
	for _, tc := range []struct {
		name   string
		hdr    http.Header
		status int
	}{
		{"no cookie", http.Header{"Origin": {e.origin}}, 401},
		{"agent token", http.Header{"Origin": {e.origin}, "Authorization": {"Bearer agent"}}, 403},
		{"token and cookie", http.Header{"Origin": {e.origin}, "Authorization": {"Bearer op"}, "Cookie": {cookie}}, 403},
		{"no origin", http.Header{"Cookie": {cookie}}, 403},
		{"foreign origin", http.Header{"Origin": {"http://evil.test"}, "Cookie": {cookie}}, 403},
		{"cross-site", http.Header{"Origin": {e.origin}, "Cookie": {cookie}, "Sec-Fetch-Site": {"cross-site"}}, 403},
	} {
		if _, st := dialLive(e, "s_1", tc.hdr); st != tc.status {
			t.Errorf("%s: %d", tc.name, st)
		}
	}
	if _, st := dialLive(e, "nope", http.Header{"Origin": {e.origin}, "Cookie": {cookie}}); st != 404 {
		t.Errorf("unknown session: %d", st)
	}
	// Admitted: this backend has no browser, so the hub says so and closes.
	ws, st := dialLive(e, "s_1", http.Header{"Origin": {e.origin}, "Cookie": {cookie}})
	if st != http.StatusSwitchingProtocols {
		t.Fatalf("admitted: %d", st)
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, b, err := ws.ReadMessage()
	if err != nil || !strings.Contains(string(b), live.CodeUnavailable) {
		t.Fatalf("first message %q %v", b, err)
	}
	// A plain GET is not a WebSocket.
	if a := e.do("GET", "/ui/ws/sessions/s_1/live", "", c, false, map[string]string{"Origin": e.origin}); a.status != 400 {
		t.Fatalf("plain GET: %d", a.status)
	}
}

func TestPagesAndAssets(t *testing.T) {
	e := newEnv(t, false)
	res, err := noRedirect().Get(e.srv.URL + "/ui")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/ui/" {
		t.Fatalf("/ui: %d", res.StatusCode)
	}
	res, err = http.Get(e.srv.URL + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	csp := res.Header.Get("Content-Security-Policy")
	if res.StatusCode != 200 || !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'self'") ||
		res.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(string(body), "assets/app.js") {
		t.Fatalf("index: %d %q", res.StatusCode, csp)
	}
	res, err = http.Get(e.srv.URL + "/ui/assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") || res.Header.Get("ETag") == "" {
		t.Fatalf("app.js: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	for _, p := range []string{"/ui/assets/nope.js", "/ui/assets/..%2findex.html", "/ui/web/index.html"} {
		res, err := http.Get(e.srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Errorf("%s served", p)
		}
	}
}

// The dashboard is small, loads nothing from elsewhere and runs no inline script.
func TestAssetsAreSelfContained(t *testing.T) {
	if n := AssetsSize(); n > 64<<10 {
		t.Fatalf("the dashboard's files take %d bytes; keep them under 64 KiB", n)
	}
	external := regexp.MustCompile(`(?i)(https?:)?//[a-z0-9.-]+\.[a-z]{2,}`)
	err := fs.WalkDir(web, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := web.ReadFile(p)
		if m := external.Find(b); m != nil {
			t.Errorf("%s refers to another host: %s", p, m)
		}
		if strings.HasSuffix(p, ".html") {
			if regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`).Match(b) || strings.Contains(string(b), " on") && regexp.MustCompile(`\son[a-z]+=`).Match(b) {
				t.Errorf("%s has inline script", p)
			}
		}
		if strings.HasSuffix(p, ".js") && regexp.MustCompile(`\.innerHTML\s*=|insertAdjacentHTML|document\.write|eval\(|new Function`).Match(b) {
			t.Errorf("%s writes HTML or evaluates strings", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A sign-in link followed from a page on the dashboard's own site (another port of the host) is
// refused unless dashboard.login_same_site is on; other sites are refused either way, and the
// code stays one-time and short-lived.
func TestSignInFromSameSite(t *testing.T) {
	follow := func(e *env, path, site string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		res, err := noRedirect().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	withOption := func(on bool) *env {
		be := &fakeBackend{}
		h := New(Options{Backend: be, Version: "test", LoginSameSite: on})
		srv := httptest.NewServer(h)
		t.Cleanup(func() {
			srv.Close()
			h.Close()
		})
		return &env{t: t, h: h, be: be, srv: srv, origin: srv.URL}
	}

	// Off (the default): refused, and the code is not spent.
	e := withOption(false)
	path, _ := e.h.NewLogin("s_1")
	if res := follow(e, path, "same-site"); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Fatalf("same-site sign-in by default: %d %v", res.StatusCode, res.Cookies())
	}
	if res := follow(e, path, ""); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the refused click spent the code: %d", res.StatusCode)
	}

	// On: other sites are still refused, and do not spend the code.
	e = withOption(true)
	path, _ = e.h.NewLogin("s_1")
	if res := follow(e, path, "cross-site"); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Fatalf("cross-site sign-in with the option: %d %v", res.StatusCode, res.Cookies())
	}
	// The same site signs in, with the same cookie as a direct visit.
	res := follow(e, path, "same-site")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/#/s/s_1" {
		t.Fatalf("same-site sign-in with the option: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	var c *http.Cookie
	for _, k := range res.Cookies() {
		if k.Name == CookieName {
			c = k
		}
	}
	if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui" {
		t.Fatalf("cookie %+v", c)
	}
	// The option changes the sign-in link only: other routes still want the same origin.
	if a := e.do("POST", "/ui/api/sessions/s_1/pause", "", c, true, map[string]string{"Sec-Fetch-Site": "same-site"}); a.status != 403 || a.code != "FORBIDDEN_ORIGIN" {
		t.Fatalf("same-site action with the option: %d %s", a.status, a.body)
	}
	// A used code is refused.
	if res := follow(e, path, "same-site"); res.StatusCode != http.StatusUnauthorized || len(res.Cookies()) != 0 {
		t.Fatalf("second use: %d", res.StatusCode)
	}
	// So is an expired one.
	path, _ = e.h.NewLogin("")
	e.h.auth.mu.Lock()
	e.h.auth.now = func() time.Time { return time.Now().Add(CodeTTL + time.Second) }
	e.h.auth.mu.Unlock()
	if res := follow(e, path, "same-site"); res.StatusCode != http.StatusUnauthorized || len(res.Cookies()) != 0 {
		t.Fatalf("expired code: %d", res.StatusCode)
	}
}
