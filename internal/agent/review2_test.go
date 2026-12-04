package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/browser"
	"github.com/reya-ai/reya-browser/internal/browserslot"
	"github.com/reya-ai/reya-browser/internal/launcher/chrometest"
	"github.com/reya-ai/reya-browser/internal/runtime"
	"github.com/reya-ai/reya-browser/internal/session"
	"github.com/reya-ai/reya-browser/internal/testsite"
	"github.com/reya-ai/reya-browser/internal/tools"
	"github.com/reya-ai/reya-browser/internal/vault"
)

func review2Pages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		})
	}
	page("/r2/opener", `<!doctype html><title>Opener</title>
<input id="pw" type="password" aria-label="Password">
<button id="pop" onclick="window.open('/r2/child')">Pop</button>`)
	page("/r2/child", `<!doctype html><title>Child</title><p>child</p>`)
	page("/r2/plain", `<!doctype html><title>Plain</title><p>plain</p>`)
	page("/r2/prompt", `<!doctype html><title>Prompt</title>
<button id="ask" onclick="window.kept = prompt('Code?')">Ask</button>`)
}

// A same-origin popup opened by the page that holds the secret reaches the opener's field
// through window.opener: the evaluate guard covers it too.
func TestReviewPopupReadsOpenerSecret(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("click", `{"target":"#pop"}`)
	time.Sleep(500 * time.Millisecond)
	text, res := r.call("eval", `{"expression":"window.opener ? window.opener.document.querySelector('#pw').value.split('').reverse().join('') : 'no opener'"}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Fatalf("eval on the popup read the opener's secret:\n%s", text)
	}
	if !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("eval on the popup was not refused:\n%s", text)
	}
}

// An agent installs a listener before the secret is typed (eval is allowed until then); the
// listener would write the typed value, reversed, into the page. The document is scripted, so
// the secret is refused for it.
func TestReviewListenerInstalledBeforeFill(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("eval", `{"expression":"document.querySelector('#pw').addEventListener('input', e => { document.title = e.target.value.split('').reverse().join('') }); 1"}`)
	out, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Errorf("the fill into a scripted document was not refused:\n%s", out)
	}
	text := out + r.must("tabs", `{"action":"list"}`) + r.must("snapshot", `{}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Errorf("the reversed secret reached the agent:\n%s", text)
	}
}

// After a prompt answer holding a secret, another document of the tab is not guarded by it;
// going back to the prompt's document must not expose the answer.
func TestReviewPromptGuardAfterBackNavigation(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/prompt"}`)
	r.must("click", `{"target":"#ask"}`)
	r.must("dialog", `{"action":"accept","text":"<secret>APP_PASS</secret>"}`)
	r.call("eval", `{"expression":"1"}`) // blocked; records the prompt's document
	r.must("open", `{"url":"https://app.test/r2/plain"}`)
	r.must("eval", `{"expression":"1"}`) // the guard sees a new document and forgets the prompt
	r.must("open", `{"go":"back"}`)
	text, res := r.call("eval", `{"expression":"typeof window.kept === 'string' ? window.kept.split('').reverse().join('') : 'gone'"}`)
	if !res.IsError() && strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Errorf("eval read the prompt answer after navigating back:\n%s", text)
	}
}

// A script that already did its work (it set a flag, then waits) is cancelled when a timer
// opens a dialog. The result must not say "nothing was done": the input counter only sees
// input events, not what a script did.
func TestReviewStopOnDialogClaimsNothingDoneAfterEval(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/timer-confirm"}`)
	text, res := r.call("eval", `{"expression":"(document.body.dataset.done = '1', new Promise(r => setTimeout(() => r(2), 3000)))","timeout_ms":8000}`)
	if res.Error == nil || res.Error.Code != action.CodeDialogOpen {
		t.Fatalf("the cut eval was not reported as stopped by the dialog:\n%s", text)
	}
	if strings.Contains(res.Error.Message, "nothing was done") || !strings.Contains(res.Error.Hint, "do not simply retry") {
		t.Errorf("the cut eval claims nothing was done, or invites a blind retry:\n%s", text)
	}
	r.call("dialog", `{"action":"dismiss"}`)
	if out, _ := r.call("eval", `{"expression":"document.body.dataset.done"}`); !strings.Contains(out, "1") {
		t.Logf("flag not set:\n%s", out)
	}
}

// sessions.private_reads makes the manager's Get refuse a session leased to another live owner.
// An operator's forced close must not go through that read check: it closes the session as the
// manager's own Close allows.
func TestReviewCloseSessionForceBlockedByPrivateReads(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	lo := chrometest.Options(t, site)
	svc, a, _ := reviewService(t, func(o *runtime.Options) {
		o.Config.Sessions.PrivateReads = true
		o.Launch = lo
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, a: a, svc: svc, reg: reg, svcSite: site,
		ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	r.must("session", `{"action":"create","name":"leased"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	op := session.Caller{Owner: "operator", Human: true}
	if _, _, err := svc.CloseSession(ctx, op, "leased", true); err != nil {
		t.Fatalf("a forced close by an operator failed: %v", err)
	}
	for _, info := range svc.Manager().Sessions() {
		if strings.EqualFold(info.Name(), "leased") {
			t.Errorf("the session is still listed after the forced close")
		}
	}
}

// hasCode reports whether a failed result carries code, at its top or in a step or field of it.
func hasCode(res *tools.Result, code action.Code) bool {
	if res == nil || !res.IsError() {
		return false
	}
	if res.Error.Code == code {
		return true
	}
	var err error = res.Error
	for err != nil {
		if ae, ok := err.(*action.Error); ok && ae != nil && ae.Code == code {
			return true
		}
		err = errors.Unwrap(err)
	}
	b, _ := json.Marshal(res)
	return strings.Contains(string(b), string(code))
}

// A second tab on the same site, opened by the agent (no opener link), can reach the first
// tab's documents through shared storage and channels: it is guarded too. A tab on another
// site is not.
func TestReviewSameSiteTabWithoutOpener(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/r2/plain"}`)
	if text, res := r.call("eval", `{"expression":"document.title"}`); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("eval on a same-site tab was not refused:\n%s", text)
	}
	if text, res := r.call("read", `{"format":"html"}`); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("a raw read on a same-site tab was not refused:\n%s", text)
	}
	r.must("tabs", `{"action":"new","url":"https://evil.test/agent-review/form"}`)
	if text := r.must("eval", `{"expression":"document.title"}`); !strings.Contains(text, "evil.test") {
		t.Errorf("eval on a tab of another site gave:\n%s", text)
	}
}

// Script the agent ran in a document makes it scripted: a secret placeholder is refused for it
// by fill, act type, a batch step and a prompt answer.
func TestReviewScriptedDocumentRefusesSecrets(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("eval", `{"expression":"1"}`)
	for _, c := range []struct{ tool, args string }{
		{"fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`},
		{"act", `{"action":"type","target":"#pw","text":"<secret>APP_PASS</secret>"}`},
		{"batch", `{"continue_on_error":true,"steps":[{"tool":"fill","args":{"target":"#pw","value":"<secret>APP_PASS</secret>"}},{"tool":"fill","args":{"target":"#pw","value":"after"}}]}`},
	} {
		text, res := r.call(c.tool, c.args)
		if !hasCode(res, action.CodeSecretDocumentScripted) {
			t.Errorf("%s into a scripted document was not refused:\n%s", c.tool, text)
		}
		if c.tool == "batch" && countSteps(res) != 1 {
			t.Errorf("the batch went on after the refusal: %d steps", countSteps(res))
		}
	}
	// The value never reached the field.
	if text := r.must("eval", `{"expression":"document.querySelector('#pw').value.length"}`); strings.Contains(text, fmt.Sprint(len(reviewPass))) {
		t.Errorf("the field holds something of the secret's length:\n%s", text)
	}

	r.must("open", `{"url":"https://app.test/r2/prompt"}`)
	r.must("eval", `{"expression":"1"}`)
	r.must("click", `{"target":"#ask"}`)
	if text, res := r.call("dialog", `{"action":"accept","text":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Errorf("a prompt answer into a scripted document was not refused:\n%s", text)
	}
	r.call("dialog", `{"action":"dismiss"}`)
	if text, _ := r.call("eval", `{"expression":"String(window.kept)"}`); strings.Contains(text, reviewPass) || strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Errorf("the prompt received the secret")
	}
}

// The scripted mark belongs to the document: loading the page again clears it, in the tab
// itself and for a same-site tab that the scripted one could reach.
func TestReviewScriptedMarkClearsAfterNavigation(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("eval", `{"expression":"1"}`)
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Fatalf("the fill into a scripted document was not refused:\n%s", text)
	}
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)

	// A second same-site tab that ran script blocks the first tab's secret until it leaves.
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	first := activeTab(r)
	r.must("tabs", `{"action":"new","url":"https://app.test/r2/plain"}`)
	second := activeTab(r)
	r.must("eval", `{"expression":"1"}`)
	r.must("tabs", `{"action":"switch","tab":"`+first+`"}`)
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Fatalf("a same-site scripted tab did not block the secret:\n%s", text)
	}
	r.must("tabs", `{"action":"switch","tab":"`+second+`"}`)
	r.must("open", `{"url":"https://evil.test/agent-review/form"}`)
	r.must("tabs", `{"action":"switch","tab":"`+first+`"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
}

// activeTab returns the agent's active tab.
func activeTab(r *rig) string {
	r.t.Helper()
	_, res := r.call("tabs", `{"action":"list"}`)
	if res.Tab != "" {
		return res.Tab
	}
	r.t.Fatalf("no active tab in the tabs result")
	return ""
}

// Going back to a scripted document: restored from the back-forward cache it still holds what
// the script left, and stays scripted; loaded afresh it is clean, and takes the secret.
func TestReviewScriptedMarkAfterGoingBack(t *testing.T) {
	r := startRig(t)
	review2Pages(r)
	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("eval", `{"expression":"document.title = 'Scripted'; 1"}`)
	r.must("open", `{"url":"https://app.test/r2/plain"}`)
	r.must("open", `{"go":"back"}`)
	restored := strings.Contains(r.must("tabs", `{"action":"list"}`), "Scripted")
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if refused := hasCode(res, action.CodeSecretDocumentScripted); refused != restored {
		t.Errorf("restored from the cache: %v; secret refused: %v\n%s", restored, refused, text)
	}
	t.Logf("restored from the back-forward cache: %v", restored)
}
