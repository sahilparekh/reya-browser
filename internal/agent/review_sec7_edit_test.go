package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// A field that holds a typed secret may only stay as typed or be replaced whole by a fill.
// Inserting one character after the value's first character and one before its last breaks both
// the start and the end of the value, so neither the whole-value masker nor the fragment masker
// (first four / last four characters of a word) would recognise what the field then holds; and
// whatever the page does with the field (an ordinary GET form puts it in the next page's address;
// a POST puts it in a request body the network log shows; many pages echo it) would show it. So
// every key that could edit, select or move text in such a field is refused.

const codeFieldEdit = "SECRET_FIELD_EDIT_REFUSED"

func sec7EditPages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /sec7/search", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Key</title>
<form action="/sec7/result"><input id="user" name="u" aria-label="User"><input id="key" name="k" type="text" aria-label="Key">
<input id="note" name="n" aria-label="Note"><button>Go</button></form>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec7/result", func(w http.ResponseWriter, req *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Result</title><p>Saved</p><p id="got">`+
			req.URL.Query().Get("u")+"|"+req.URL.Query().Get("n")+`</p>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec7/framed", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Framed</title><iframe src="/sec7/inner" width="400" height="200"></iframe>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec7/inner", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><p>inner-login</p><form action="/sec7/result"><input id="u" name="k" type="text" aria-label="User"></form>`)
	})
}

// sec7Inner is the secret's inside: what an edit that keeps the value's two ends but splits them
// off would leave recognisable to no masker.
func sec7Inner() string { return reviewPass[1 : len(reviewPass)-1] }

// mustRefuseEdit checks that a call is refused with the field-edit code.
func mustRefuseEdit(t *testing.T, r *rig, why, tool, args string) {
	t.Helper()
	text, res := r.call(tool, args)
	if codeOf(res) != codeFieldEdit {
		t.Errorf("%s: %s %s: code %q, want %s:\n%s", why, tool, args, codeOf(res), codeFieldEdit, text)
	}
}

// noInner checks that nothing the agent can read shows the inside of the secret.
func noInner(t *testing.T, r *rig) {
	t.Helper()
	out := r.must("tabs", `{"action":"list"}`) + r.must("snapshot", `{"mode":"full"}`) +
		r.must("network", `{"action":"list","filter":{"scope":"session"}}`) + r.must("console", `{}`)
	r.outMu.Lock()
	out += r.out.String()
	r.outMu.Unlock()
	if strings.Contains(out, sec7Inner()) {
		t.Errorf("the agent sees the inside of the typed secret (%q):\n%s", sec7Inner(), out)
	}
}

func TestReviewEditedSecretEscapesMasking(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	// Caret after the first character, insert a space; caret before the last character, insert a
	// space; then submit the form. The first editing key is refused, and nothing after it is sent.
	mustRefuseEdit(t, r, "editing keys in the secret's field", "act",
		`{"action":"press","target":"#key","keys":"Home ArrowRight Space End ArrowLeft Space Enter"}`)
	// Enter alone submits the field as typed.
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	noInner(t, r)
}

// The same in a password field, on a page that shows what its field holds (the rig's echo page:
// title, address, console, page text, a request).
func TestReviewEditedPasswordEchoed(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/echo"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	mustRefuseEdit(t, r, "editing keys in the password field", "act",
		`{"action":"press","target":"#pw","keys":"Home ArrowRight Space End ArrowLeft Space"}`)
	r.must("click", `{"target":"#echo"}`)
	waitSnapshot(r, "Hi ", 10*time.Second)
	noInner(t, r)
}

// Trimming an end, letters, word deletion, select-all, undo, typing and appending: all refused,
// with and without a target, and with the focus put there by a click.
func TestReviewSecretFieldEditsRefused(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	for _, keys := range []string{"Backspace", "Delete", "End Backspace", "Home Delete", "x", "Shift+X", "Control+Backspace",
		"Alt+Backspace", "Meta+Backspace", "ControlOrMeta+A", "ControlOrMeta+Z", "ArrowLeft", "Space", "Shift+Home", "Insert"} {
		mustRefuseEdit(t, r, "a key in the secret's field", "act", `{"action":"press","target":"#key","keys":"`+keys+`"}`)
	}
	mustRefuseEdit(t, r, "typing into the secret's field", "act", `{"action":"type","target":"#key","text":"z"}`)
	mustRefuseEdit(t, r, "typing a secret after the secret", "act", `{"action":"type","target":"#key","text":"<secret>APP_PASS</secret>"}`)
	mustRefuseEdit(t, r, "appending to the secret's field", "fill", `{"target":"#key","value":"zz","append":true}`)
	// No target: the keys go to whatever has the focus, put on the field by a click.
	r.must("click", `{"target":"#key"}`)
	mustRefuseEdit(t, r, "Backspace sent to the focused secret field", "act", `{"action":"press","keys":"Backspace"}`)
	mustRefuseEdit(t, r, "a letter sent to the focused secret field", "act", `{"action":"press","keys":"q"}`)
	mustRefuseEdit(t, r, "text typed into the focused secret field", "act", `{"action":"type","text":"q"}`)
	// Focus put there by focus, and the drag of the field's text is refused.
	r.must("act", `{"action":"focus","target":"#key"}`)
	mustRefuseEdit(t, r, "Delete after focus", "act", `{"action":"press","keys":"Delete"}`)
	if _, res := r.call("act", `{"action":"drag","target":"#key","to":"#note"}`); !res.IsError() {
		t.Errorf("a drag of the secret's field was not refused")
	}
	// Tab from the user field lands in the secret's field: the letter after it is refused.
	r.must("act", `{"action":"focus","target":"#user"}`)
	mustRefuseEdit(t, r, "a letter after Tab moved into the secret field", "act", `{"action":"press","keys":"Tab q"}`)
	// The field still holds the secret whole: the submitted form shows it masked, never edited.
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	noInner(t, r)
}

// A login flow: user name typed, secret filled, Tab between fields, Enter submits. Typing into
// the other fields of the page works.
func TestReviewSecretFieldLoginFlowWorks(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("act", `{"action":"type","target":"#user","text":"ana"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("act", `{"action":"type","target":"#user","text":"-b"}`) // the user field is not locked
	r.must("act", `{"action":"press","target":"#user","keys":"Backspace Backspace"}`)
	r.must("act", `{"action":"press","target":"#user","keys":"Tab"}`) // into the secret's field
	r.must("act", `{"action":"press","keys":"Tab"}`)                  // and out of it, to the note
	r.must("act", `{"action":"type","text":"hello"}`)
	r.must("act", `{"action":"press","keys":"Shift+Tab"}`) // back into the secret's field
	r.must("act", `{"action":"press","keys":"Escape"}`)
	r.must("act", `{"action":"press","keys":"Enter"}`)
	snap := waitSnapshot(r, "Saved", 10*time.Second)
	if !strings.Contains(snap, "ana|hello") {
		t.Errorf("the form did not carry what was typed into the other fields:\n%s", snap)
	}
	noInner(t, r)
}

// A fill replaces the whole value: with another secret the field stays locked; with plain text
// it is unlocked and keys work again. Undo stays refused in the tab, since it could bring the
// replaced secret back.
func TestReviewSecretFieldFillReplaces(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	mustRefuseEdit(t, r, "a key after the secret was filled again", "act", `{"action":"press","target":"#key","keys":"Backspace"}`)
	r.must("fill", `{"target":"#key","value":"plain-words"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"End Backspace Backspace"}`)
	r.must("act", `{"action":"type","target":"#key","text":"xy"}`)
	mustRefuseEdit(t, r, "undo in the tab", "act", `{"action":"press","target":"#key","keys":"ControlOrMeta+Z"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	if u := r.must("tabs", `{"action":"list"}`); !strings.Contains(u, "k=plain-worxy") {
		t.Errorf("the replaced field did not take the keys:\n%s", u)
	}
	noInner(t, r)
}

// A field in a frame: keys sent to it with no target, the focus followed into the frame.
func TestReviewSecretFieldInFrameLocked(t *testing.T) {
	r := startRig(t)
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/framed"}`)
	snap := waitSnapshot(r, "inner-login", 10*time.Second)
	m := frameRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed field:\n%s", snap)
	}
	r.must("fill", `{"target":"`+m[1]+`","value":"<secret>APP_PASS</secret>"}`)
	mustRefuseEdit(t, r, "a key into the framed field", "act", `{"action":"press","target":"`+m[1]+`","keys":"Home ArrowRight Space"}`)
	r.must("click", `{"target":"`+m[1]+`"}`)
	mustRefuseEdit(t, r, "Backspace to the focused framed field", "act", `{"action":"press","keys":"Backspace"}`)
	mustRefuseEdit(t, r, "text to the focused framed field", "act", `{"action":"type","text":"q"}`)
	r.must("act", `{"action":"press","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	noInner(t, r)
}

// The lock is about the field, not about script: it holds with secrets.eval_guard = document.
func TestReviewSecretFieldLockedUnderDocumentRule(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.EvalGuard = runtime.EvalGuardDocument })
	sec7EditPages(r)
	r.must("open", `{"url":"https://app.test/sec7/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	mustRefuseEdit(t, r, "editing keys under the document rule", "act",
		`{"action":"press","target":"#key","keys":"Home ArrowRight Space End ArrowLeft Space"}`)
	mustRefuseEdit(t, r, "Backspace under the document rule", "act", `{"action":"press","target":"#key","keys":"Backspace"}`)
	mustRefuseEdit(t, r, "typing under the document rule", "act", `{"action":"type","target":"#key","text":"q"}`)
	r.must("act", `{"action":"type","target":"#note","text":"ok"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	noInner(t, r)
}

// History back to a page the browser does not keep loads it again and puts the typed secret back
// into the field, in a document the tool never typed into: the field is locked there too until a
// fill replaces it.
func TestReviewRestoredSecretFieldLocked(t *testing.T) {
	r := startRig(t)
	sec3RestorePages(r)
	r.must("open", `{"url":"https://app.test/sec3/restore"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("open", `{"url":"https://app.test/sec3/next"}`)
	r.must("open", `{"go":"back"}`)
	waitSnapshot(r, "Save", 10*time.Second)
	mustRefuseEdit(t, r, "editing keys in the restored field", "act",
		`{"action":"press","target":"#key","keys":"Home ArrowRight Space End ArrowLeft Space"}`)
	mustRefuseEdit(t, r, "typing into the restored field", "act", `{"action":"type","target":"#key","text":"q"}`)
	r.must("fill", `{"target":"#key","value":"plain"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"End Backspace"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"Enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	noInner(t, r)
}
