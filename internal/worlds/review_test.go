package worlds_test

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// cspPage is a page whose Content-Security-Policy forbids eval (no
// 'unsafe-eval'), as many large sites do. Its nonce'd script records any
// CSP violation the page can observe.
const cspPage = `<!doctype html><html><head>
<meta http-equiv="Content-Security-Policy" content="script-src 'nonce-r3v13w'">
<script nonce="r3v13w">
try { (0, eval)('1'); document.documentElement.dataset.pageEval = 'allowed'; } catch (e) { document.documentElement.dataset.pageEval = 'blocked'; }
document.addEventListener('securitypolicyviolation', function (e) {
  document.documentElement.dataset.violations = (document.documentElement.dataset.violations || '') + e.violatedDirective + ';';
});
</script></head><body>csp</body></html>`

func cspURL() string { return "data:text/html," + url.PathEscape(cspPage) }

// Call (callFunctionOn through the world's handle) is not subject to the
// page's CSP: it works and the page sees no violation.
func TestReviewCallWorksUnderStrictCSP(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, cspURL())
	var n int
	if err := env.reg.CallValue(ctxT(t), s, "", `function () { return 1 + 1 }`, nil, &n); err != nil || n != 2 {
		t.Fatalf("Call under CSP = %d, %v", n, err)
	}
	var v string
	if err := env.reg.CallValue(ctxT(t), s, "", `function () { return document.documentElement.dataset.violations || '' }`, nil, &v); err != nil {
		t.Fatal(err)
	}
	if v != "script-src;" {
		t.Errorf("the page observed CSP violations after Call: %q", v)
	}
}

// Evaluate wraps the expression in an indirect eval inside the isolated
// world. The isolated world is not bound by the page's CSP: Evaluate works on
// a page without 'unsafe-eval' and the page observes no violation. The
// control proves the CSP is enforced in the page's own world.
func TestReviewEvaluateWorksUnderStrictCSP(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, cspURL())
	res, err := env.reg.Evaluate(ctxT(t), s, "", "1 + 1", worlds.CallOptions{ReturnByValue: true})
	if err != nil || res == nil || string(res.Value) != "2" {
		t.Fatalf("Evaluate on a CSP page without unsafe-eval: value %v, err %v", res, err)
	}
	var v string
	if err := env.reg.CallValue(ctxT(t), s, "", `function () { return document.documentElement.dataset.violations || '' }`, nil, &v); err != nil {
		t.Fatal(err)
	}
	// The page's own blocked eval at load is one violation; Evaluate must
	// add none.
	if v != "script-src;" {
		t.Errorf("the page observed a CSP violation caused by Evaluate: %q", v)
	}
	var pageEval string
	if err := env.reg.CallValue(ctxT(t), s, "", `function () { return document.documentElement.dataset.pageEval }`, nil, &pageEval); err != nil {
		t.Fatal(err)
	}
	if pageEval != "blocked" {
		t.Errorf("control: the page's own eval was %q; the fixture's CSP is not in force", pageEval)
	}
}

// A context id handed out before a cross-site navigation (a renderer swap)
// is no longer accepted by the validator: a call naming it would need the
// main-world grant. After Close no context id is accepted at all.
func TestReviewStaleContextRefusedAfterRendererSwapAndClose(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	w, err := env.reg.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	pol := env.b.Conn().Policy()
	check := func(id int64) bool {
		params, _ := json.Marshal(map[string]any{"expression": "1", "contextId": id})
		return pol.Check(context.Background(), cdp.CallInfo{SessionID: string(s.ID()), TargetType: "page",
			Method: "Runtime.evaluate", Params: params}).Allowed()
	}
	if !check(int64(w.ContextID)) {
		t.Fatal("a live isolated world is not accepted")
	}
	env.nav(t, s, "https://evil.test/")
	if check(int64(w.ContextID)) {
		t.Errorf("context %d from before a cross-site navigation is still accepted", w.ContextID)
	}
	w2, err := env.reg.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	var host string
	env.value(t, s, `function () { return location.host }`, &host)
	if host != "evil.test" || !check(int64(w2.ContextID)) {
		t.Errorf("after the swap: host %q, new world accepted %v", host, check(int64(w2.ContextID)))
	}
	env.reg.Close()
	if check(int64(w2.ContextID)) {
		t.Error("a context id is still accepted after the registry closed")
	}
}
