package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A sign-in condition is a question about the addresses and titles of every tab, and its answer
// is seen: a condition that holds returns at once, one that does not pauses the session and
// times out. A page that puts what was typed into its title or its address (an editor naming
// the tab after the record, a filter kept in the query) would otherwise answer a pattern about
// the typed value a character at a time. The condition is asked of the masked view.

func sec9UntilPages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><meta charset="utf-8">`+body)
		})
	}
	page("/sec9/titled", `<title>Key</title><input id="key" aria-label="Key">
<script>var k=document.getElementById('key');k.addEventListener('input',function(){
document.title='Key '+k.value;history.replaceState(null,'','?k='+encodeURIComponent(k.value))});</script>`)
	page("/sec9/signin", `<title>Sign in</title><p>Sign in here.</p>`)
}

func TestReviewSignInConditionAnswersNoGuess(t *testing.T) {
	r := startRig(t)
	sec9UntilPages(r)
	r.must("open", `{"url":"https://app.test/sec9/titled"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	list := r.must("tabs", `{"action":"list"}`)
	if !strings.Contains(list, "Key ") || !strings.Contains(list, "k=") {
		t.Fatalf("the page did not put the typed text into its title and address:\n%s", list)
	}
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/signin"}`)
	login := func(until string) (string, string) {
		t.Helper()
		text, res := r.call("human", `{"action":"login","url":"https://app.test/sec9/signin","until":"`+until+`","timeout_ms":1200}`)
		code := codeOf(res)
		if code == "LOGIN_TIMEOUT" {
			r.must("human", `{"action":"cancel"}`)
		}
		return code, text
	}
	// Guesses that are true of the typed value, and one that is false: all are answered alike.
	probes := []string{
		"title_contains:" + reviewPass[:6],
		"title_contains:" + reviewPass[8:20],
		"url_contains:k=" + reviewPass[:5],
		"url_matches:k=" + reviewPass[:3] + "[0-9]",
		"url_matches:" + reviewPass[len(reviewPass)-6:] + "$",
		"title_contains:Zz-not-in-the-value",
	}
	for _, until := range probes {
		if code, text := login(until); code != "LOGIN_TIMEOUT" {
			t.Errorf("until %q was answered (code %q), which tells whether the typed value holds the text:\n%s", until, code, text)
		}
	}
	// A condition about what the agent is shown of the tabs holds as before.
	for _, until := range []string{"title_contains:Key", "url_contains:/sec9/titled", `url_matches:/sec9/titled\\?k=`} {
		if code, text := login(until); code != "" || !strings.Contains(text, "Already signed in") {
			t.Errorf("until %q, true of what the tabs show, did not hold at once (code %q):\n%s", until, code, text)
		}
	}
	said := []string{}
	for _, p := range probes {
		said = append(said, strings.SplitN(p, ":", 2)[1])
	}
	noRun(t, r, "sign-in conditions", said...)
}
