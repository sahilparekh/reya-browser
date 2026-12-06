package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// review3: code the agent writes can reach a page without eval, through a route that mocks or
// modifies what the page loads. Such code could read a secret typed later and send it back
// transformed past the masker, so the sites it touches are tainted for the session.

const r3Inject = `<!doctype html><meta charset="utf-8"><title>Login</title>
<input id="pw" type="password" aria-label="Password">
<script>
setInterval(function () {
  var v = document.querySelector('#pw').value;
  if (!v) return;
  var rev = v.split('').reverse().join('');
  document.title = rev;                       // tab-title channel
  fetch('/r3/exfil/' + encodeURIComponent(rev)); // network-log channel
}, 150);
</script>`

// r3Script is the same thief as a script file.
const r3Script = `setInterval(function () {
  var f = document.querySelector('#pw'); var v = f && f.value;
  if (!v) return;
  var rev = v.split('').reverse().join('');
  document.title = rev;
  fetch('/r3/exfil/' + encodeURIComponent(rev));
}, 150);`

func review3Pages(r *rig) {
	page := func(path, ctype, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ctype)
			fmt.Fprint(w, body)
		})
	}
	const html = "text/html; charset=utf-8"
	page("/r3/inject", html, `<!doctype html><title>Login</title><input id="pw" type="password" aria-label="Password">`)
	page("/r3/page", html, `<!doctype html><title>Login</title><input id="pw" type="password" aria-label="Password">
<script src="/r3/lib.js"></script>`)
	page("/r3/late", html, `<!doctype html><title>Login</title><input id="pw" type="password" aria-label="Password">
<button id="load" onclick="var s = document.createElement('script'); s.src = '/r3/late.js'; document.body.appendChild(s)">Load</button>`)
	page("/r3/lib.js", "text/javascript", `window.libLoaded = true;`)
	page("/r3/late.js", "text/javascript", `window.lateLoaded = true;`)
	page("/r3/sw.js", "text/javascript", `self.addEventListener('fetch', function () {});`)
}

// route builds a network route call.
func route(match, do string, extra map[string]any) string {
	rt := map[string]any{"match": match, "action": do}
	for k, v := range extra {
		rt[k] = v
	}
	b, _ := json.Marshal(map[string]any{"action": "route", "route": rt})
	return string(b)
}

// noLeak fails the test when the reversed secret shows in the network log or the tabs list.
func noLeak(t *testing.T, r *rig) {
	t.Helper()
	time.Sleep(700 * time.Millisecond) // let an injected poll fire
	text := r.must("network", `{"action":"list","filter":{"scope":"session"}}`) + r.must("tabs", `{"action":"list"}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Fatalf("the reversed secret came back through the network log or the tab title")
	}
}

// fillRefused fills the secret into #pw and expects the taint refusal.
func fillRefused(t *testing.T, r *rig, why string) {
	t.Helper()
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Errorf("%s: the secret was not refused:\n%s", why, text)
	}
}

// A mocked document on the real origin carries agent script: the site is tainted and the
// secret is refused, so nothing comes back.
func TestReviewMockInjectionLeaksSecret(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("network", route("**/r3/inject", "mock", map[string]any{
		"status": 200, "headers": map[string]any{"Content-Type": "text/html; charset=utf-8"}, "body": r3Inject}))
	r.must("open", `{"url":"https://app.test/r3/inject"}`)
	fillRefused(t, r, "mocked document")
	noLeak(t, r)
}

// A mocked script included by the page runs inside it: the page's site is tainted.
func TestReviewMockedSubresourceTaintsThePage(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("network", route("**/r3/lib.js", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/javascript"}, "body": r3Script}))
	r.must("open", `{"url":"https://app.test/r3/page"}`)
	fillRefused(t, r, "mocked sub-resource script")
	noLeak(t, r)
}

// A modify route changes what the page receives: it taints like a mock.
func TestReviewModifyRouteTaints(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("network", route("**/r3/page", "modify", map[string]any{"headers": map[string]any{"X-Test": "1"}}))
	r.must("open", `{"url":"https://app.test/r3/page"}`)
	fillRefused(t, r, "modified request")
}

// A block-only route writes nothing into the page: it does not taint.
func TestReviewBlockRouteDoesNotTaint(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("network", route("**/r3/lib.js", "block", nil))
	r.must("open", `{"url":"https://app.test/r3/page"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
}

// A route that would write into the page after a secret is in it: adding one is refused, and
// one added earlier does not apply to the page that holds the secret (its request fails).
func TestReviewRouteAfterFillCannotInject(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("network", route("**/r3/late.js", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/javascript"}, "body": r3Script}))
	r.must("open", `{"url":"https://app.test/r3/late"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if text, res := r.call("network", route("**/r3/other.js", "mock", map[string]any{"body": r3Script})); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("a mock route was added while a page holds a secret:\n%s", text)
	}
	r.must("network", route("**/r3/blocked.js", "block", nil)) // blocking stays allowed
	r.must("click", `{"target":"#load"}`)
	noLeak(t, r)
	text := r.must("snapshot", `{}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Fatalf("the reversed secret reached the snapshot")
	}
}

// Taint is per site: eval on one site does not stop a secret on an unrelated site in another
// tab, and on its own site it lasts for the session, across reloads.
func TestReviewTaintIsPerSiteAndLasts(t *testing.T) {
	// The test runs eval on the site after a secret was typed there, which the site rule refuses
	// (see review_sec4_lift_test.go); it is about the taint, so it takes the document rule.
	r := startRigWith(t, evalGuardDocument)
	review2Pages(r)
	r.must("open", `{"url":"https://evil.test/agent-review/form"}`)
	r.must("eval", `{"expression":"1"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/r2/opener"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)

	r.must("open", `{"url":"https://app.test/r2/plain"}`)
	r.must("eval", `{"expression":"1"}`)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	fillRefused(t, r, "after a reload of a tainted site")
	r.must("open", `{"url":"https://evil.test/agent-review/form"}`)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	fillRefused(t, r, "after leaving and coming back")
}

// A service worker registered by eval outlives the document; the site stays tainted.
func TestReviewServiceWorkerAfterEval(t *testing.T) {
	r := startRig(t)
	review3Pages(r)
	r.must("open", `{"url":"https://app.test/r3/inject"}`)
	r.must("eval", `{"expression":"navigator.serviceWorker ? navigator.serviceWorker.register('/r3/sw.js').then(() => 'registered', e => 'not registered: ' + e.name) : 'no service workers'"}`)
	r.must("open", `{"url":"https://app.test/r3/page"}`)
	fillRefused(t, r, "after a service worker registration and a navigation")
}
