package agent

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// window.name belongs to the window, not to the document or the site. A page that keeps a draft
// of its form in window.name leaves the value in the window when the tab moves to another site:
// the Chrome these tests run keeps it across a cross-site navigation of the same tab, whether the
// agent opens the new address or the window has an opener or a popup it opened. So a tab that
// held a secret stays covered wherever it goes, with every tab linked to it by an opener.

func sec5NamePages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	// The app's start page opens its sign-in form in a popup, as many sign-in flows do.
	r.svcSite.HandleFunc("app.test", "GET /sec5/home", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Home</title>
<button id="signin" onclick="window.open('/sec5/login','signin','width=480,height=400')">Sign in</button>`)
	})
	// The sign-in form keeps a draft of what is typed in window.name.
	r.svcSite.HandleFunc("app.test", "GET /sec5/login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<input id="key" type="text" aria-label="Key">
<script>const k=document.getElementById('key');k.addEventListener('input',()=>{window.name=k.value});</script>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec5/plain", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><title>Plain</title><p>Plain page</p>`)
	})
	r.svcSite.HandleFunc("idp.test", "GET /sec5/fresh", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><title>Fresh</title><p>Fresh page</p>`)
	})
}

const sec5ReadName = `{"expression":"(window.name||'empty').split('').reverse().join('')"}`

// The agent types a secret into the app's sign-in popup, then moves the popup and the window
// that opened it to another site. Both stay covered: window.name still holds what the app put in
// it, and the two windows hold references to each other.
func TestReviewWindowNameCarriesSecretAcrossSites(t *testing.T) {
	r := startRig(t)
	sec5NamePages(r)
	r.must("open", `{"url":"https://app.test/sec5/home"}`)
	r.must("click", `{"target":"#signin"}`)
	waitSnapshot(r, "Key", 10*time.Second)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	evalRefused(t, r, "in the popup right after the fill", `{"expression":"1"}`)

	// Move the popup (the active tab, t3) to another site, then the window that opened it (t2).
	r.must("open", `{"url":"https://evil.test/sec5/plain"}`)
	r.must("tabs", `{"action":"switch","tab":"t2"}`)
	r.must("open", `{"url":"https://evil.test/sec5/plain"}`)
	evalRefused(t, r, "in the opener after both moved to another site", sec5ReadName)
	r.must("tabs", `{"action":"switch","tab":"t3"}`)
	evalRefused(t, r, "in the popup after both moved to another site", sec5ReadName)
	// The site the covered tabs went to is covered too: its pages had the window to read.
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec5/plain"}`)
	evalRefused(t, r, "in a new tab on the site the covered tabs went to", `{"expression":"1"}`)
	// A new tab on a site no secret reached stays usable.
	r.must("tabs", `{"action":"new","url":"https://idp.test/sec5/fresh"}`)
	evalAllowed(t, r, "in a new tab on a site no secret reached", `{"expression":"document.title"}`)
}

// The simplest form: the agent types a secret on the app's sign-in page, then opens a page of
// another site in the same tab. Chrome keeps window.name across that navigation, so the tab stays
// covered.
func TestReviewWindowNameSurvivesSameTabNavigation(t *testing.T) {
	r := startRig(t)
	sec5NamePages(r)
	r.must("open", `{"url":"https://app.test/sec5/login"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("open", `{"url":"https://evil.test/sec5/plain"}`)
	evalRefused(t, r, "in the same tab on another site", sec5ReadName)
	// Copying and value-testing selectors follow the same rule there.
	if res := r.quietCall("act", `{"action":"press","keys":"Control+C"}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("copy in the covered tab on another site: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
	if res := r.quietCall("wait", `{"for":"element","value":"css=p[id^=\"x\"]","timeout_ms":300}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("a partial-value selector in the covered tab on another site: code %q, want SECRET_EVALUATE_BLOCKED", codeOf(res))
	}
	r.must("tabs", `{"action":"new","url":"https://idp.test/sec5/fresh"}`)
	evalAllowed(t, r, "in a new tab on a site no secret reached", `{"expression":"1"}`)
}
