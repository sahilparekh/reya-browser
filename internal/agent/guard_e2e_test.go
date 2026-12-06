package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// guardPages adds the pages these tests use to the rig's site.
func guardPages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		})
	}
	page("/guard/form", `<!doctype html><meta charset="utf-8"><title>Guard</title>
<input id="pw" type="password" aria-label="Password">
<button id="push" onclick="history.pushState(null, '', '/guard/form#step2')">Next step</button>
<a id="away" href="/guard/plain">Leave</a>`)
	for _, host := range []string{"app.test", "evil.test"} {
		r.svcSite.HandleFunc(host, "GET /guard/prompt", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><title>Prompt</title><p id="out">none</p>
<button id="ask" onclick="const v = prompt('Code?'); document.getElementById('out').textContent = v === null ? 'cancelled' : 'got ' + v.length + ' chars'">Ask</button>`)
		})
	}
	page("/guard/plain", `<!doctype html><title>Plain</title><p>Nothing secret here</p>`)
	page("/guard/confirm", `<!doctype html><title>Confirm</title>
<button id="go" onclick="document.body.dataset.clicked = '1'; confirm('Really?')">Go</button>`)
	page("/guard/title", `<!doctype html><meta charset="utf-8"><title>`+strings.Repeat("x", 70)+reviewPass+` tail</title><p>t</p>`)
}

// Once a secret is typed into a page, scripts and raw reads are refused on that tab for as long
// as that document lives: same-document navigation keeps the block. A new document of the site
// lifts the block on raw reads; scripts stay refused on the site (secrets.eval_guard = site),
// unless the operator chose the document rule, where a new document lifts both.
func TestEvaluateGuardFollowsTheDocument(t *testing.T) {
	for _, mode := range []string{runtime.EvalGuardSite, runtime.EvalGuardDocument} {
		t.Run(mode, func(t *testing.T) { evaluateGuardFollowsTheDocument(t, mode) })
	}
}

func evaluateGuardFollowsTheDocument(t *testing.T, mode string) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.EvalGuard = mode })
	guardPages(r)
	r.must("open", `{"url":"https://app.test/guard/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	blocked := func(when string) {
		t.Helper()
		for _, c := range [][2]string{
			{"eval", `{"expression":"1+1"}`},
			{"eval", `{"expression":"1+1","world":"main"}`},
			{"read", `{"format":"html"}`},
			{"read", `{}`},
		} {
			_, res := r.call(c[0], c[1])
			if res.Error == nil || res.Error.Code != vault.CodeEvaluateBlocked {
				t.Errorf("%s: %s %s = %+v", when, c[0], c[1], res.Error)
			}
		}
	}
	blocked("after the fill")
	r.must("click", `{"target":"#push"}`)
	blocked("after a same-document navigation")
	r.must("click", `{"target":"#away"}`)
	r.must("wait", `{"for":"title","value":"Plain"}`)
	text, res := r.call("eval", `{"expression":"1+1"}`)
	switch {
	case mode == runtime.EvalGuardSite && (res.Error == nil || res.Error.Code != vault.CodeEvaluateBlocked):
		t.Errorf("eval on the next document of the site (site rule) = %+v:\n%s", res.Error, text)
	case mode == runtime.EvalGuardDocument && (res.IsError() || !strings.Contains(text, "2")):
		t.Errorf("eval on the next document (document rule):\n%s", text)
	}
	if text, res := r.call("read", `{}`); res.IsError() || !strings.Contains(text, "Nothing secret") {
		t.Errorf("read on the next document:\n%s", text)
	}
}

// A click whose page opens a confirm dialog did its work: it is reported as done, says it was
// interrupted, and the dialog waits for an answer.
func TestWatchedClickInterruptedByDialog(t *testing.T) {
	r := startRig(t)
	guardPages(r)
	r.must("open", `{"url":"https://app.test/guard/confirm"}`)
	text, res := r.call("click", `{"target":"#go"}`)
	if res.IsError() {
		t.Fatalf("the click was reported as failed:\n%s", text)
	}
	d, _ := res.Data.(map[string]any)
	if d[runtime.Interrupted] != "dialog" {
		t.Errorf("data = %#v", res.Data)
	}
	found := false
	for _, n := range res.Notices {
		found = found || n.Type == "input.stopped"
	}
	if !found {
		t.Errorf("no interrupted notice:\n%s", text)
	}
	r.must("dialog", `{"action":"accept"}`)
	if text, _ := r.call("eval", `{"expression":"document.body.dataset.clicked"}`); !strings.Contains(text, "1") {
		t.Errorf("the click did not reach the page:\n%s", text)
	}
}

// Text cut for display is masked first, and a value cut short by a lower layer (the snapshot
// header clips long titles) is hidden from its first characters on.
func TestMaskBeforeCutInTabsAndTitles(t *testing.T) {
	r := startRig(t)
	guardPages(r)
	opened := r.must("open", `{"url":"https://app.test/guard/title"}`)
	snap := r.must("snapshot", `{}`)
	tabs := r.must("tabs", `{"action":"list"}`)
	for _, s := range []string{opened, snap, tabs} {
		if strings.Contains(s, reviewPass[:6]) {
			t.Errorf("part of the secret shows:\n%s", s)
		}
	}
	if !strings.Contains(snap, "[secret:APP_PASS") {
		t.Errorf("the snapshot header does not mark the cut secret:\n%s", snap)
	}
}

// A prompt answered with a secret: authorised against the dialog's own page, typed only there,
// and the tab is then guarded like a field that received one.
func TestPromptAnswerWithSecret(t *testing.T) {
	r := startRig(t)
	guardPages(r)
	r.must("open", `{"url":"https://evil.test/guard/prompt"}`)
	r.must("click", `{"target":"#ask"}`)
	if _, res := r.call("dialog", `{"action":"accept","text":"<secret>APP_PASS</secret>"}`); !res.IsError() {
		t.Fatal("a secret was typed into a prompt on a site outside its domains")
	}
	r.must("dialog", `{"action":"dismiss"}`)

	r.must("open", `{"url":"https://app.test/guard/prompt"}`)
	r.must("click", `{"target":"#ask"}`)
	r.must("dialog", `{"action":"accept","text":"<secret>APP_PASS</secret>"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	if want := fmt.Sprintf("got %d chars", len(reviewPass)); !strings.Contains(snap, want) {
		t.Errorf("the page did not get the answer (%q):\n%s", want, snap)
	}
	if _, res := r.call("eval", `{"expression":"1+1"}`); res.Error == nil || res.Error.Code != vault.CodeEvaluateBlocked {
		t.Errorf("eval after a secret prompt answer = %+v", res.Error)
	}
	r.must("open", `{"url":"https://app.test/guard/plain"}`)
	if _, res := r.call("eval", `{"expression":"1+1"}`); res.Error == nil || res.Error.Code != vault.CodeEvaluateBlocked {
		t.Errorf("eval on the next document of the site the prompt answer went to = %+v", res.Error)
	}
	if text, res := r.call("read", `{}`); res.IsError() || !strings.Contains(text, "Nothing secret") {
		t.Errorf("read on the next document: %s", text)
	}
}
