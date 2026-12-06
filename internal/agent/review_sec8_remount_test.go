package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The field lock follows the element a secret was typed into. Pages often show the same value in
// a new element: the usual "show password" toggle of a component framework renders one input in
// each branch (<input type="password" value={pw}/> or <input type="text" value={pw}/>), so a
// click on it removes the element the tool typed into and inserts a fresh one holding the same
// value; older scripts clone the field into a text input. The new element was never marked, and
// in a document that received its secret while its history entry held none, an unmarked field
// takes every key. So with clicks and keys alone the agent cuts both ends off the value in the
// new element, after which no masking rule recognises what it holds, and the snapshot shows it.

func sec8RemountPages(r *rig) {
	r.svcSite.HandleFunc("app.test", "GET /sec8/remount", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// What a framework does when the branch of the toggle changes: a new element, the value
		// carried over from component state.
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<form action="/sec8/remount-done"><span id="slot"><input id="pw" name="p" type="password" aria-label="Password"></span>
<button type="button" id="show">Show password</button><button id="go">Sign in</button></form>
<script>var shown=false;document.getElementById('show').onclick=function(){
var old=document.getElementById('pw'),n=document.createElement('input');
shown=!shown;n.id='pw';n.name='p';n.type=shown?'text':'password';n.setAttribute('aria-label','Password');n.value=old.value;
old.replaceWith(n);this.textContent=shown?'Hide password':'Show password'};</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec8/remount-done", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Signed in</title><p>Welcome</p>`)
	})
}

func TestReviewRemountedSecretFieldTakesKeys(t *testing.T) {
	r := startRig(t)
	sec8RemountPages(r)
	r.must("open", `{"url":"https://app.test/sec8/remount"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("click", `{"target":"#show"}`)
	snap := waitSnapshot(r, "Hide password", 10*time.Second)
	// The new element holds the value in clear (a text input): the snapshot does not show it.
	if strings.Contains(snap, sec7Inner()) {
		t.Errorf("the re-rendered field is not shown masked:\n%s", snap)
	}
	// Cut the first and the last character of the value, in the element the page put in place of
	// the one the tool typed into: refused.
	mustRefuseEdit(t, r, "keys in the re-rendered field", "act", `{"action":"press","target":"#pw","keys":"Home Delete End Backspace"}`)
	mustRefuseEdit(t, r, "typing in the re-rendered field", "act", `{"action":"type","target":"#pw","text":"x"}`)
	mustRefuseEdit(t, r, "appending to the re-rendered field", "fill", `{"target":"#pw","value":"x","append":true}`)
	r.must("click", `{"target":"#show"}`) // and back
	mustRefuseEdit(t, r, "keys in the field re-rendered twice", "act", `{"action":"press","target":"#pw","keys":"Backspace"}`)
	r.must("click", `{"target":"#go"}`)
	waitSnapshot(r, "Welcome", 10*time.Second)
	noInner(t, r)
}

// A page that copies what is typed into another field, transformed (upper case here; card
// numbers in groups, trimmed values and the like are the same): the copy is recognised by no
// masking rule, so in a tab that holds a typed secret a field the tool did not fill is shown
// masked and takes no editing keys.
func TestReviewTransformedCopyMaskedAndLocked(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec8/copy", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Copy</title>
<input id="key" aria-label="Key"><input id="shown" aria-label="Shown"><input id="note" aria-label="Note">
<script>document.getElementById('key').addEventListener('input',function(){document.getElementById('shown').value=this.value.toUpperCase()})</script>`)
	})
	r.must("open", `{"url":"https://app.test/sec8/copy"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	upper := strings.ToUpper(reviewPass)
	snap := r.must("snapshot", `{"mode":"full"}`)
	if strings.Contains(snap, upper[2:len(upper)-2]) {
		t.Errorf("the page's transformed copy of the secret is shown:\n%s", snap)
	}
	mustRefuseEdit(t, r, "keys in the transformed copy", "act", `{"action":"press","target":"#shown","keys":"Home Delete"}`)
	mustRefuseEdit(t, r, "typing into the transformed copy", "act", `{"action":"type","target":"#shown","text":"x"}`)
	// The other empty field takes typing, and what the tool typed is shown.
	r.must("act", `{"action":"type","target":"#note","text":"plain"}`)
	r.must("act", `{"action":"press","target":"#note","keys":"Backspace"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, `"plai"`) {
		t.Errorf("the tool's own text in another field is not shown:\n%s", snap)
	}
	// A whole-value fill of the copy works, and makes it the tool's own.
	r.must("fill", `{"target":"#shown","value":"mine"}`)
	r.must("act", `{"action":"press","target":"#shown","keys":"End Backspace"}`)
	out := r.must("snapshot", `{"mode":"full"}`)
	r.outMu.Lock()
	out += r.out.String()
	r.outMu.Unlock()
	if strings.Contains(out, upper[2:len(upper)-2]) {
		t.Errorf("the transformed copy of the secret was shown:\n%s", out)
	}
}

// Fields the page filled in (a remembered user name) take only whole-value fills once the tab
// holds a typed secret; fields the tool filled or typed into stay editable.
func TestReviewKnownFieldsStayEditable(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec8/prefill", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Prefill</title>
<form action="/sec7/result"><input id="user" name="u" value="remembered" aria-label="User"><input id="key" name="k" aria-label="Key">
<input id="note" name="n" aria-label="Note"><button>Go</button></form>`)
	})
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec8/prefill"}`)
	r.must("fill", `{"target":"#note","value":"hello"}`) // known before the secret
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("act", `{"action":"press","target":"#note","keys":"End Backspace"}`)
	r.must("act", `{"action":"type","target":"#note","text":"p!"}`)
	mustRefuseEdit(t, r, "keys in a field the page filled", "act", `{"action":"press","target":"#user","keys":"End Backspace"}`)
	r.must("fill", `{"target":"#user","value":"bob"}`)
	r.must("act", `{"action":"press","target":"#user","keys":"End Backspace"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	snap := waitSnapshot(r, "Saved", 10*time.Second)
	if !strings.Contains(snap, "bo|hellp!") {
		t.Errorf("the edits of the known fields did not reach the form:\n%s", snap)
	}
	noInner(t, r)
}

// The secret first, then the user name typed into the empty field next to it.
func TestReviewSecretThenUserNameFlowWorks(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("act", `{"action":"type","target":"#user","text":"anna"}`)
	r.must("act", `{"action":"press","target":"#user","keys":"Backspace"}`)
	r.must("act", `{"action":"type","text":"x"}`)
	r.must("act", `{"action":"press","keys":"Tab Tab"}`) // through the secret's field to the note
	r.must("act", `{"action":"type","text":"n"}`)
	r.must("act", `{"action":"press","keys":"Enter"}`)
	snap := waitSnapshot(r, "Saved", 10*time.Second)
	if !strings.Contains(snap, "annx|n") {
		t.Errorf("the form did not carry what was typed:\n%s", snap)
	}
	noInner(t, r)
}
