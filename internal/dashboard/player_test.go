package dashboard

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// domBackend is the fake backend with DOM recordings.
type domBackend struct {
	*fakeBackend
	st *record.Store
	on *bool
}

func (b domBackend) DOMRecording(id string) (runtime.DOMRecording, error) {
	out := runtime.DOMRecording{Session: id, On: *b.on}
	if s, ok := b.st.DOMStatusOf(id); ok {
		out.DOMMeta = s.DOMMeta
	}
	return out, nil
}

func (b domBackend) SetDOMRecording(_ context.Context, id string, on bool) (runtime.DOMRecording, error) {
	*b.on = on
	return b.DOMRecording(id)
}

func (b domBackend) DOM(id string, q record.DOMQuery) (record.DOMPage, error) {
	return b.st.ReadDOM(id, q)
}

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(b)
}

// The player is a page of its own: sandboxed by its policy, framed only by the dashboard, loading
// nothing but its two scripts, connecting nowhere.
func TestPlayerIsSandboxed(t *testing.T) {
	e := newEnv(t, false)
	res, body := get(t, e.srv.URL+"/ui/player")
	csp := res.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'nonce-", "img-src data:", "frame-src 'none'",
		"frame-ancestors 'self'", "form-action 'none'", "base-uri 'none'", "sandbox allow-scripts allow-same-origin"} {
		if !strings.Contains(csp, want) {
			t.Errorf("player policy lacks %s: %s", want, csp)
		}
	}
	if strings.Contains(csp, "connect-src") || strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "allow-forms") ||
		strings.Contains(csp, "allow-popups") || strings.Contains(csp, "allow-top-navigation") {
		t.Errorf("player policy allows too much: %s", csp)
	}
	if res.StatusCode != 200 || res.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Errorf("player: %d %s", res.StatusCode, res.Header.Get("X-Frame-Options"))
	}
	if regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`).MatchString(body) || regexp.MustCompile(`\son[a-z]+=`).MatchString(body) {
		t.Error("the player page has inline script")
	}
	nonce := regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9_-]{20,})'`).FindStringSubmatch(csp)
	srcs := regexp.MustCompile(`<script nonce="([^"]+)" src="([^"]+)"`).FindAllStringSubmatch(body, -1)
	if nonce == nil || len(srcs) != 2 || srcs[0][2] != "/ui/assets/rrweb-replay.js" || srcs[1][2] != "/ui/assets/player.js" ||
		srcs[0][1] != nonce[1] || srcs[1][1] != nonce[1] {
		t.Errorf("player scripts %v, policy %s", srcs, csp)
	}
	if strings.Contains(csp, "script-src 'self'") {
		t.Errorf("the player's scripts are allowed by origin: %s", csp)
	}
	if res.Header.Get("X-DNS-Prefetch-Control") != "off" {
		t.Error("the player does not turn DNS prefetching off")
	}
	// Each load has its own nonce.
	if res2, _ := get(t, e.srv.URL+"/ui/player"); res2.Header.Get("Content-Security-Policy") == csp {
		t.Error("two loads of the player share a nonce")
	}
	if !strings.Contains(body, ".replayer-wrapper") {
		t.Error("the replayer's style sheet is not inlined")
	}
	res, body = get(t, e.srv.URL+"/ui/assets/rrweb-replay.js")
	if res.StatusCode != 200 || res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" ||
		!strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(body, "rrwebReplay") {
		t.Errorf("replay script: %d %v", res.StatusCode, res.Header)
	}
	res, _ = get(t, e.srv.URL+"/ui/assets/player.js")
	if res.StatusCode != 200 || res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Errorf("player.js: %d %v", res.StatusCode, res.Header)
	}
	// The dashboard may frame only itself.
	res, _ = get(t, e.srv.URL+"/ui/")
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("index policy %s", csp)
	}
	app, _ := web.ReadFile("web/assets/app.js")
	if !strings.Contains(string(app), `sandbox: 'allow-scripts allow-same-origin'`) || strings.Contains(string(app), "postMessage(m, '*')") {
		t.Error("the dashboard does not frame the player sandboxed, or posts to any origin")
	}
	pj, _ := web.ReadFile("web/assets/player.js")
	if !strings.Contains(string(pj), "e.source !== window.parent || e.origin !== location.origin") || !strings.Contains(string(pj), "UNSAFE_replayCanvas: false") {
		t.Error("the player takes messages from others or replays canvas with scripts")
	}
}

func TestDOMRoutes(t *testing.T) {
	st, err := record.Open(record.Options{Root: filepath.Join(t.TempDir(), "rec"), Masker: plainMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	on := false
	be := domBackend{&fakeBackend{}, st, &on}
	h := New(Options{Backend: be, Version: "test"})
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	e := &env{t: t, h: h, be: be.fakeBackend, srv: srv, origin: srv.URL}
	c := e.signIn()

	if a := e.do("GET", "/ui/api/sessions/work/dom", "", c, true, nil); a.status != 200 || a.data["next"].(float64) != 0 {
		t.Fatalf("empty: %d %s", a.status, a.body)
	}
	snap := json.RawMessage(`[{"type":4,"timestamp":1,"data":{"href":"https://app.test/?k=SECRETVALUE"}},{"type":2,"timestamp":2,"data":{"node":{"type":0,"id":1,"childNodes":[]}}}]`)
	if _, err := st.AppendDOM(record.SessionRef{ID: "s_1", Name: "work"}, record.DOMBatch{Tab: "t1", Events: snap}); err != nil {
		t.Fatal(err)
	}
	a := e.do("GET", "/ui/api/sessions/work/dom?tab=t1", "", c, true, nil)
	if a.status != 200 || len(a.data["batches"].([]any)) != 1 || strings.Contains(a.body, "SECRETVALUE") {
		t.Fatalf("dom: %d %s", a.status, a.body)
	}
	if a := e.do("GET", "/ui/api/sessions/work/recording", "", c, true, nil); a.status != 200 || a.data["on"] != false || a.data["events"].(float64) != 2 {
		t.Fatalf("status: %d %s", a.status, a.body)
	}
	// Changing it takes the dashboard's header and origin.
	if a := e.do("POST", "/ui/api/sessions/work/recording", `{"dom":true}`, c, false, nil); a.status != 403 || on {
		t.Fatalf("without the header: %d", a.status)
	}
	if a := e.do("POST", "/ui/api/sessions/work/recording", `{"dom":true}`, c, true, nil); a.status != 200 || !on {
		t.Fatalf("turn on: %d %s", a.status, a.body)
	}
	if a := e.do("POST", "/ui/api/sessions/work/recording", `{}`, c, true, nil); a.status != 400 {
		t.Fatalf("empty body: %d", a.status)
	}
	// What the sandboxed player would send (an opaque origin, so cross-site) is refused.
	if a := e.do("GET", "/ui/api/sessions/work/dom", "", c, false, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "null"}); a.status != 403 {
		t.Fatalf("from the player's origin: %d", a.status)
	}
	// The API answers only what the dashboard's own pages load: fetches, and screenshots as images
	// and pages. A replayed page that gets the browser to load an API URL as anything else (a
	// script preload, a style sheet) is refused.
	same := func(dest string) map[string]string {
		return map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Dest": dest}
	}
	for _, dest := range []string{"script", "style", "iframe", "image", "document", "font", "object"} {
		if a := e.do("GET", "/ui/api/sessions/work/dom", "", c, false, same(dest)); a.status != 403 {
			t.Errorf("the API loaded as %s: %d", dest, a.status)
		}
	}
	if a := e.do("GET", "/ui/api/sessions/work/dom", "", c, false, same("empty")); a.status != 200 {
		t.Errorf("a fetch from the dashboard: %d", a.status)
	}
	if a := e.do("GET", "/ui/api/sessions/work/thumb", "", c, false, same("image")); a.status == 403 {
		t.Errorf("a screenshot as an image: %d %s", a.status, a.body)
	}
	if a := e.do("GET", "/ui/api/sessions/work/thumb", "", c, false, same("script")); a.status != 403 {
		t.Errorf("a screenshot as a script: %d", a.status)
	}
	if a := e.do("GET", "/ui/api/sessions/work/dom", "", nil, true, nil); a.status != 401 {
		t.Fatalf("signed out: %d", a.status)
	}
	plain := newEnv(t, false)
	if a := plain.do("GET", "/ui/api/sessions/work/dom", "", plain.signIn(), true, nil); a.status != 404 {
		t.Fatalf("no DOM log: %d", a.status)
	}
}
