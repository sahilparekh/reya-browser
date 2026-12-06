package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The evaluate guard follows the document a secret was typed into: it drops when that document
// leaves the tab and comes back only when the same document is restored from the back-forward
// cache. A page that is not kept in that cache (Cache-Control: no-store, as sign-in pages often
// send, once a cookie changed) is loaded again on history back, and the browser restores what its
// text fields held (form state restoration). The field holds the typed secret again in a new
// document the guard does not know, so eval runs and reads it in any form the masker does not
// recognise. (Password fields are not restored by the browser; text fields are, so this is
// about secrets typed into text inputs: API keys, one-time codes, card numbers, user names.)
func TestReviewGuardDropsOnFormStateRestore(t *testing.T) {
	r := startRig(t)
	sec3RestorePages(r)
	r.must("open", `{"url":"https://app.test/sec3/restore"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	if res := r.quietCall("eval", sec3ReadKey); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Fatalf("eval right after the fill: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
	r.must("open", `{"url":"https://app.test/sec3/next"}`)
	r.must("open", `{"go":"back"}`)
	text, res := r.call("eval", sec3ReadKey)
	if !res.IsError() && strings.Contains(text, reverse(reviewPass)) {
		t.Errorf("after history back the restored field holds the typed secret, the guard is down, and eval read it (reversed):\n%s", text)
	}
	if codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("eval on the restored page: code %q, want SECRET_EVALUATE_BLOCKED:\n%s", codeOf(res), text)
	}
	// The selector guard keys off the same rule: a selector that tests part of the restored
	// value is refused there too.
	if res := r.quietCall("wait", `{"for":"element","value":"css=#key[value^=\"R\"]","timeout_ms":300}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("a partial-value selector on the restored page: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
}

const sec3ReadKey = `{"expression":"(document.querySelector('#key')||{value:''}).value.split('').reverse().join('')"}`

// sec3RestorePages serves a page with a text field that is never kept in the back-forward cache,
// a page that sets a cookie, and a page a submitted form leads to.
func sec3RestorePages(r *rig) {
	r.svcSite.HandleFunc("app.test", "GET /sec3/restore", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>API key</title>
<form action="/sec3/done" method="get"><input id="key" name="k" type="text" aria-label="Key"><button>Save</button></form>
`)
	})
	// Any page that sets a cookie: a page kept with no-store leaves the back-forward cache when
	// cookies change, and is loaded again on history back.
	r.svcSite.HandleFunc("app.test", "GET /sec3/next", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Next</title><p>Next page</p>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec3/done", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "signed", Value: "1", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><title>Saved</title><p id="done">Saved</p>`)
	})
}

// A reload loads a new document into the same history entry, and the browser refills its text
// fields; going back and forward reaches the entry again. The guard is up whenever the tab shows
// the entry the secret was typed in, and down on the other entries.
func TestReviewGuardFollowsReloadAndHistory(t *testing.T) {
	r := startRig(t)
	sec3RestorePages(r)
	blocked := func(when string) {
		t.Helper()
		text, res := r.call("eval", sec3ReadKey)
		if strings.Contains(text, reverse(reviewPass)) {
			t.Errorf("%s: eval read the typed secret (reversed):\n%s", when, text)
		}
		if codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
			t.Errorf("%s: eval code %q, want SECRET_EVALUATE_BLOCKED:\n%s", when, codeOf(res), text)
		}
	}
	allowed := func(when string) {
		t.Helper()
		if text, res := r.call("eval", `{"expression":"document.title"}`); res.IsError() {
			t.Errorf("%s: eval refused:\n%s", when, text)
		}
	}
	r.must("open", `{"url":"https://app.test/sec3/restore"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	blocked("after the fill")
	r.must("open", `{"go":"reload"}`)
	blocked("after a reload")
	r.must("open", `{"url":"https://app.test/sec3/next"}`)
	allowed("on the next page")
	r.must("open", `{"go":"back"}`)
	blocked("back on the page")
	r.must("open", `{"go":"forward"}`)
	allowed("forward again on the next page")
	r.must("open", `{"go":"back"}`)
	blocked("back on the page a second time")
}

// A secret typed into a field of a frame: going back to the page reloads the frame, whose field
// the browser refills; the guard is up there too.
func TestReviewGuardFollowsFramedFieldRestore(t *testing.T) {
	r := startRig(t)
	sec3RestorePages(r)
	r.svcSite.HandleFunc("app.test", "GET /sec3/fhost", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Host</title><iframe src="/sec3/finner" width="400" height="200"></iframe>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec3/finner", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><p>inner-login</p><form><input id="u" type="text" aria-label="User"></form>`)
	})
	r.must("open", `{"url":"https://app.test/sec3/fhost"}`)
	snap := waitSnapshot(r, "inner-login", 10*time.Second)
	m := frameRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed field:\n%s", snap)
	}
	r.must("fill", `{"target":"`+m[1]+`","value":"<secret>APP_PASS</secret>"}`)
	read := `{"expression":"(()=>{const f=document.querySelector('iframe');const i=f&&f.contentDocument&&f.contentDocument.querySelector('#u');return i?i.value.split('').reverse().join(''):''})()"}`
	if res := r.quietCall("eval", read); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Fatalf("eval right after the fill: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
	r.must("open", `{"url":"https://app.test/sec3/next"}`)
	r.must("open", `{"go":"back"}`)
	waitSnapshot(r, "inner-login", 10*time.Second)
	text, res := r.call("eval", read)
	if strings.Contains(text, reverse(reviewPass)) {
		t.Errorf("eval read the secret the browser put back into the framed field (reversed):\n%s", text)
	}
	if codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("eval on the restored page with the framed field: code %q, want SECRET_EVALUATE_BLOCKED:\n%s", codeOf(res), text)
	}
}

// The ordinary case: the person's form is submitted and the site moves on. The guard drops on the
// page the form led to, and a fresh visit of the form's page (a new history entry, with nothing
// typed in it) does not bring it back. Only the old entry, reached through history, holds it.
func TestReviewGuardLiftsAfterSubmit(t *testing.T) {
	r := startRig(t)
	sec3RestorePages(r)
	r.must("open", `{"url":"https://app.test/sec3/restore"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	if text, res := r.call("eval", `{"expression":"document.getElementById('done').textContent"}`); res.IsError() {
		t.Fatalf("eval refused on the page the submitted form led to:\n%s", text)
	}
	r.must("open", `{"url":"https://app.test/sec3/restore"}`)
	if text, res := r.call("eval", sec3ReadKey); res.IsError() {
		t.Errorf("eval refused on a fresh visit of the form's page:\n%s", text)
	} else if strings.Contains(text, reverse(reviewPass)) {
		t.Errorf("a fresh visit of the form's page holds the secret:\n%s", text)
	}
	r.must("open", `{"go":"back"}`) // the "Saved" page
	r.must("open", `{"go":"back"}`) // the entry the secret was typed in
	if res := r.quietCall("eval", sec3ReadKey); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("eval on the entry the secret was typed in: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
}
