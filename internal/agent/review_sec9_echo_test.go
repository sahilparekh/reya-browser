package agent

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// An ordinary settings form does not keep a typed value where it was typed: the agent types an
// API key into it and saves, the server stores it, and the settings page that follows (a new
// document in a new history entry, after the usual redirect) shows the saved key in the same
// text input, as most settings pages do. That page never received a typed secret. The secret
// rules follow the value there all the same: the tab is one the secret reached, and the site is
// one it was typed on, so the field is hidden and takes only a whole-value fill, in that tab, in
// a new tab, under either eval_guard setting and in a later session of a kept profile.

func sec9EchoPages(r *rig) {
	var mu sync.Mutex
	saved := ""
	r.svcSite.HandleFunc("app.test", "GET /sec9/settings", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		v := saved
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Settings</title>
<form method="post" action="/sec9/settings"><label>API key <input id="key" name="key" type="text" value="%s"></label>
<input id="nick" name="nick" aria-label="Nickname">
<button id="save">Save</button></form>`, html.EscapeString(v))
	})
	r.svcSite.HandleFunc("app.test", "POST /sec9/settings", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		mu.Lock()
		saved = req.PostForm.Get("key")
		mu.Unlock()
		http.Redirect(w, req, "/sec9/settings?saved=1", http.StatusSeeOther)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec9/prefilled", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Elsewhere</title>
<input id="q" aria-label="Search" value="prefilled words"><div id="ed" contenteditable="true" aria-label="Draft">a draft the page wrote</div>`)
	})
}

// secretRun returns six characters in a row of a host secret that s shows, or "".
func secretRun(s string) string {
	for _, v := range []string{reviewPass, reviewPIN} {
		for i := 0; i+6 <= len(v); i++ {
			if strings.Contains(s, v[i:i+6]) {
				return v[i : i+6]
			}
		}
	}
	return ""
}

// noRun fails the test when anything the rig returned so far shows six characters in a row of a
// host secret. said is text the test's own calls carried (a guess an agent makes), which a
// result may repeat. It returns whether it failed, and empties what was collected when it did,
// so the rig's own check at the end does not say the same again.
func noRun(t *testing.T, r *rig, when string, said ...string) bool {
	t.Helper()
	r.outMu.Lock()
	out := r.out.String()
	r.outMu.Unlock()
	for _, v := range said {
		out = strings.ReplaceAll(out, v, "")
	}
	run := secretRun(out)
	if run == "" {
		return false
	}
	at := strings.Index(out, run)
	t.Errorf("%s: the agent was shown a part of a typed secret (%q): …%s…", when, run, out[max(0, at-300):min(len(out), at+300)])
	r.outMu.Lock()
	r.out.Reset()
	r.outMu.Unlock()
	return true
}

// saveKey types the host secret into the settings form and saves it; the tab then shows the
// settings page again, a new document, with the saved key in its field.
func saveKey(r *rig, session string) {
	r.t.Helper()
	s := ""
	if session != "" {
		s = `,"session":"` + session + `"`
	}
	r.must("open", `{"url":"https://app.test/sec9/settings"`+s+`}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"`+s+`}`)
	r.must("click", `{"target":"#save"`+s+`}`)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.must("snapshot", `{"mode":"full"`+s+`}`), "saved=1") {
		if time.Now().After(deadline) {
			r.t.Fatal("the settings page did not come back after the save")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// echoedKeyLocked checks the settings page the active tab shows: the echoed key is hidden and
// takes no edit, a fill replaces it, and the page's other fields work.
func echoedKeyLocked(t *testing.T, r *rig, where string) {
	t.Helper()
	snap := r.must("snapshot", `{"mode":"full"}`)
	if !strings.Contains(snap, "API key") || !strings.Contains(snap, "••••••") {
		t.Errorf("%s: the echoed key is not shown as a hidden value:\n%s", where, snap)
	}
	for _, keys := range []string{"End Backspace Home Delete", "Backspace", "x", "ArrowLeft", "Space", "ControlOrMeta+A", "ControlOrMeta+Z"} {
		mustRefuseEdit(t, r, where+": a key in the field that holds the echoed key", "act", `{"action":"press","target":"#key","keys":"`+keys+`"}`)
	}
	mustRefuseEdit(t, r, where+": typing into the echoed key", "act", `{"action":"type","target":"#key","text":"z"}`)
	mustRefuseEdit(t, r, where+": appending to the echoed key", "fill", `{"target":"#key","value":"zz","append":true}`)
	mustRefuseEdit(t, r, where+": appending a secret to the echoed key", "fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","append":true}`)
	r.must("click", `{"target":"#key"}`)
	mustRefuseEdit(t, r, where+": Delete sent to the focused field", "act", `{"action":"press","keys":"Delete"}`)
	if _, res := r.call("act", `{"action":"drag","target":"#key","to":"#nick"}`); !res.IsError() {
		t.Errorf("%s: a drag of the echoed key was not refused", where)
	}
	// read is refused while a field holds the value whole, and never writes a field's value.
	r.call("read", `{"format":"html"}`)
	r.call("read", `{}`)
	r.must("tabs", `{"action":"list"}`)
	// Another field of the page, empty: the tool's own text goes in, key by key, and is shown.
	r.must("act", `{"action":"type","target":"#nick","text":"ana"}`)
	r.must("act", `{"action":"press","target":"#nick","keys":"x Backspace"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "ana") {
		t.Errorf("%s: the text the tool typed into another field is not shown:\n%s", where, snap)
	}
	noRun(t, r, where)
	// A fill replaces the echoed key whole; the field is then the tool's own.
	r.must("fill", `{"target":"#key","value":"plain words"}`)
	r.must("act", `{"action":"press","target":"#key","keys":"End Backspace"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "plain word") {
		t.Errorf("%s: the field the tool filled is not shown or not editable:\n%s", where, snap)
	}
	noRun(t, r, where+", after the fill")
}

func TestReviewSavedKeyEchoedIntoFieldIsLocked(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	saveKey(r, "")
	// The saved key, shown by the site in the new page's field, takes no editing key, and
	// nothing shows what is left of it.
	text, res := r.call("act", `{"action":"press","target":"#key","keys":"End Backspace Home Delete"}`)
	if codeOf(res) != codeFieldEdit {
		t.Errorf("keys that cut the ends off the echoed key were not refused: code %q:\n%s", codeOf(res), text)
	}
	if snap := r.must("snapshot", `{"mode":"full"}`); strings.Contains(snap, sec7Inner()) {
		t.Errorf("the snapshot shows all but the two end characters of the typed secret:\n%s", snap)
	}
	echoedKeyLocked(t, r, "the tab the secret was typed in")
}

// The same page opened in a new tab: no secret was ever typed in that tab, and nothing links
// it to the first; the site is what the rules go by.
func TestReviewSavedKeyEchoedInNewTabIsLocked(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	saveKey(r, "")
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/settings?again=1"}`)
	echoedKeyLocked(t, r, "a new tab on the site")
}

// The operator's eval_guard = "document" gives script back; the lock and the hiding stay.
func TestReviewSavedKeyEchoedLockedUnderDocumentRule(t *testing.T) {
	r := startRigWith(t, evalGuardDocument)
	sec9EchoPages(r)
	saveKey(r, "")
	echoedKeyLocked(t, r, "the same tab under the document rule")
	saveKey(r, "")
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/settings?again=1"}`)
	echoedKeyLocked(t, r, "a new tab under the document rule")
}

// A kept profile carries the sites a secret reached into its later sessions, where the site
// still shows what it saved.
func TestReviewSavedKeyEchoedInLaterSessionIsLocked(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	r.must("session", `{"action":"create","name":"k1","profile":"keeps9"}`)
	saveKey(r, "k1")
	r.must("session", `{"action":"close","name":"k1"}`)
	r.must("session", `{"action":"create","name":"k2","profile":"keeps9"}`)
	r.must("open", `{"url":"https://app.test/sec9/settings?later=1","session":"k2"}`)
	snap := r.must("snapshot", `{"mode":"full","session":"k2"}`)
	if !strings.Contains(snap, "••••••") {
		t.Errorf("a later session of the kept profile shows the echoed key's field unhidden:\n%s", snap)
	}
	mustRefuseEdit(t, r, "keys in the echoed key in a later session", "act",
		`{"action":"press","target":"#key","keys":"End Backspace Home Delete","session":"k2"}`)
	r.must("snapshot", `{"mode":"full","session":"k2"}`)
	r.call("read", `{"format":"html","session":"k2"}`)
	noRun(t, r, "a later session of the kept profile")
}

// A site no secret reached, in a tab of its own, is as it was: what its fields hold is shown,
// and they take keys. So is every tab of a session that typed no secret.
func TestReviewUncoveredSiteAndTabUnaffected(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	check := func(when string) {
		t.Helper()
		snap := r.must("snapshot", `{"mode":"full"}`)
		if !strings.Contains(snap, "prefilled words") || !strings.Contains(snap, "a draft the page wrote") {
			t.Errorf("%s: the page's own text in its fields is not shown:\n%s", when, snap)
		}
		r.must("act", `{"action":"press","target":"#q","keys":"End Backspace Backspace x"}`)
		r.must("act", `{"action":"type","target":"#ed","text":" and more"}`)
		r.must("fill", `{"target":"#q","value":"again","append":true}`)
		snap = r.must("snapshot", `{"mode":"full"}`)
		if !strings.Contains(snap, "prefilled worxagain") || !strings.Contains(snap, "and more") {
			t.Errorf("%s: the edits did not land:\n%s", when, snap)
		}
		if html := r.must("read", `{"format":"html"}`); !strings.Contains(html, "a draft the page wrote") {
			t.Errorf("%s: read leaves out the editable text:\n%s", when, html)
		}
		// Keys outside a text field reach the page as before.
		r.must("act", `{"action":"press","keys":"Escape"}`)
	}
	r.must("open", `{"url":"https://evil.test/sec9/prefilled"}`)
	check("before any secret")
	saveKey(r, "")
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec9/prefilled?after=1"}`)
	check("a new tab on another site, after the secret")
}
