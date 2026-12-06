package agent

import (
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// An address can end in a text directive ("#:~:text=word"): the browser looks for the word in
// the page it loads, in what its text fields hold too, and scrolls to it. Where the page stands
// then answers whether a field holds the word, and no masking sees the question. The agent can
// ask it with an address it gives, with a link on a page it wrote, or with a redirect from its
// own server.

func sec9DirectivePages(r *rig) {
	var mu sync.Mutex
	saved := ""
	r.svcSite.HandleFunc("app.test", "GET /sec9/long", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		v := saved
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Long</title><p>Top of the page</p><a id="self" href="#:~:text=Host">jump</a><div style="height:4000px"></div>
<form method="post" action="/sec9/long"><label>API key <input id="key" name="key" type="text" value="%s"></label><button id="save">Save</button></form>
<p id="foot">Footer words</p><div style="height:4000px"></div>`, html.EscapeString(v))
	})
	r.svcSite.HandleFunc("app.test", "POST /sec9/long", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		mu.Lock()
		saved = req.PostForm.Get("key")
		mu.Unlock()
		http.Redirect(w, req, "/sec9/long?saved=1", http.StatusSeeOther)
	})
	// A page the agent wrote, on another site: links that carry a guess of a word of the secret.
	r.svcSite.HandleFunc("evil.test", "GET /sec9/links", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Links</title>
<a id="a" href="https://app.test/sec9/long?via=link#:~:text=Host">one</a>
<a id="f" href="https://app.test/sec9/long?via=foot#:~:text=Footer">two</a>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec9/bounce", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "https://app.test/sec9/long?via=bounce#:~:text=Secret", http.StatusFound)
	})
}

// atTop reports whether a snapshot's header says the page stands at its top.
func atTop(snap string) bool { return strings.Contains(snap, "scroll 0/") }

// tellsScroll reports whether a result says where the page stands, other than at its top.
func tellsScroll(text string) bool {
	return regexp.MustCompile(`scroll [1-9]\d*/\d`).MatchString(text)
}

func TestReviewTextDirectiveAnswersNoGuess(t *testing.T) {
	r := startRig(t)
	sec9DirectivePages(r)
	const blocked = "SECRET_EVALUATE_BLOCKED"

	// An address the agent gives is loaded without its directive: the page stands at its top.
	r.must("open", `{"url":"https://app.test/sec9/long?a=1#:~:text=Footer"}`)
	if snap := r.must("snapshot", `{}`); !atTop(snap) || strings.Contains(snap, ":~:") {
		t.Errorf("an address given with a text directive was loaded with it:\n%s", snap)
	}
	// Before the session holds any secret, a link with a directive works as it does for anyone.
	r.must("open", `{"url":"https://evil.test/sec9/links"}`)
	r.must("click", `{"target":"#f"}`)
	if snap := r.must("snapshot", `{}`); atTop(snap) {
		t.Errorf("before any secret, a link with a text directive did not scroll the page:\n%s", snap)
	}
	// No secret is typed into a page that was reached with a directive: the browser may still be
	// looking for the text.
	if text, res := r.call("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`); codeOf(res) != blocked {
		t.Errorf("a secret typed into a page reached with a text directive: code %q, want %s:\n%s", codeOf(res), blocked, text)
	}
	// In a new tab, at the same address given by the agent, the secret goes in.
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/long?b=1#:~:text=Footer"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("click", `{"target":"#save"}`)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.must("snapshot", `{"mode":"full"}`), "saved=1") {
		if time.Now().After(deadline) {
			t.Fatal("the page did not come back after the save")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// The same address with a guess: the agent's own address loses its directive.
	r.must("open", `{"url":"https://app.test/sec9/long?saved=1#:~:text=Host"}`)
	if snap := r.must("snapshot", `{}`); !atTop(snap) {
		t.Errorf("an address given with a guess scrolled the page that holds the secret:\n%s", snap)
	}
	r.must("open", `{"url":"https://app.test/sec9/long?c=1#:~:text=Host"}`)
	if snap := r.must("snapshot", `{}`); !atTop(snap) {
		t.Errorf("an address given with a guess scrolled the page that holds the secret:\n%s", snap)
	}

	// A link on the agent's own page takes a tab to the site with a guess: the tab is told
	// nothing more, by the click itself or by anything after it.
	spent := func(how string) {
		t.Helper()
		for _, c := range [][2]string{
			{"snapshot", `{}`}, {"snapshot", `{"mode":"full"}`}, {"screenshot", `{"format":"png"}`},
			{"wait", `{"for":"text","value":"Footer words","timeout_ms":500}`}, {"wait", `{"for":"time","value":"100"}`},
			{"act", `{"action":"scroll","direction":"down"}`}, {"act", `{"action":"hover","target":"#foot"}`},
			{"click", `{"target":"#foot"}`}, {"read", `{}`}, {"open", `{"url":"https://app.test/sec9/long?d=1"}`},
		} {
			text, res := r.call(c[0], c[1])
			if codeOf(res) != blocked {
				t.Errorf("%s: %s %s on the tab: code %q, want %s:\n%s", how, c[0], c[1], codeOf(res), blocked, text)
			}
			if tellsScroll(text) {
				t.Errorf("%s: %s %s tells where the page stands:\n%s", how, c[0], c[1], text)
			}
		}
	}
	// A link inside the page itself (one the site shows in text a user wrote, say) asks the
	// same question without leaving the page.
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/long?e=1"}`)
	text, res := r.call("click", `{"target":"#self"}`)
	if tellsScroll(text) {
		t.Errorf("the click on a link with a guess inside the page (code %q) tells where the page stands:\n%s", codeOf(res), text)
	}
	spent("after a link with a text directive inside the page")
	r.must("tabs", `{"action":"close"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec9/links"}`)
	text, res = r.call("click", `{"target":"#a"}`)
	if codeOf(res) != blocked || tellsScroll(text) {
		t.Errorf("the click that followed a link with a guess: code %q, want %s and no word of where the page stands:\n%s", codeOf(res), blocked, text)
	}
	spent("after a link with a text directive")
	// The tab closes, and the address opens in a new one, without the directive.
	r.must("tabs", `{"action":"close"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/sec9/long?via=link#:~:text=Host"}`)
	if snap := r.must("snapshot", `{}`); !atTop(snap) {
		t.Errorf("the address opened again scrolled the page:\n%s", snap)
	}
	// A redirect from the agent's own server does the same as its link.
	text, res = r.call("open", `{"url":"https://evil.test/sec9/bounce"}`)
	if codeOf(res) != blocked || tellsScroll(text) {
		t.Errorf("an address that redirects to one with a guess: code %q, want %s and no word of where the page stands:\n%s", codeOf(res), blocked, text)
	}
	spent("after a redirect to an address with a text directive")
	r.must("tabs", `{"action":"close"}`)
	// A tab on a site no secret reached still follows such links.
	r.svcSite.HandleFunc("other.test", "GET /sec9/own", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Own</title><a id="o" href="/sec9/owntall#:~:text=Footer">go</a>`)
	})
	r.svcSite.HandleFunc("other.test", "GET /sec9/owntall", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Own tall</title><p>Top</p><div style="height:4000px"></div><p>Footer words</p><div style="height:4000px"></div>`)
	})
	r.must("tabs", `{"action":"new","url":"https://other.test/sec9/own"}`)
	r.must("click", `{"target":"#o"}`)
	if snap := r.must("snapshot", `{}`); atTop(snap) {
		t.Errorf("on a site no secret reached, a link with a text directive did not scroll:\n%s", snap)
	}
	noRun(t, r, "text directives")
}
