package agent

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// sec13Pages registers, on the secret's own site, a page that shows nothing of its address and
// a search page that repeats its query (as most search pages do).
func sec13Pages(r *rig) {
	r.svcSite.HandleFunc("app.test", "GET /sec13/plain", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Plain</title><p>plain</p>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec13/search", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Search</title><p>Results for: %s</p>`, html.EscapeString(req.URL.Query().Get("q")))
	})
}

// Before a value is known, the agent leaves tabs standing on the secret's own site at
// addresses it wrote: a list of candidates in the query. Nothing is judged then (no value is
// known). It then asks for the secret, and a person provides it. The tab's address and the
// page's text come from the secret's own site, and used to be labelled there, at no strike:
// one call (`tabs list`) said which of the candidates is the value, and an address holds
// about two hundred thousand eight-digit candidates.
//
// A page that was open before a value was known is no place of the value's own. What it holds
// of the value is judged like the arguments of a call: the result is withheld whole, the tab
// is closed and a strike is recorded, once for each tab that held it. A tab whose list does
// not hold the value is shown as written.
func TestReviewAddressWrittenBeforeAValueIsKnownAnswersNoGuess(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.GuessLimit = 0 })
	sec12Pages(r)
	sec13Pages(r)

	hit := strings.Join(sec12List("hit"), "+")
	miss := strings.Join(sec12List("miss"), "+")
	// Two tabs: one whose address holds the value among 300 candidates, one that does not; and
	// a search page that repeats a list in its text.
	r.must("open", `{"url":"https://app.test/sec13/plain?g=`+hit+`"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/sec13/plain?g=`+miss+`"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/sec13/search?q=`+hit+`"}`)
	time.Sleep(500 * time.Millisecond)
	_, bres := r.call("tabs", `{"action":"list"}`)
	before := r.a.Render(bres, tools.ModeJSON)
	noStrikes(t, r, "before the value is known")

	// The agent asks for the secret for the site its tab shows; the person provides it.
	out := sec12Request(t, r, sec12Name, "sign in to app.test", sec12Value)
	if !strings.Contains(out, "was provided") {
		t.Fatalf("the request was not answered:\n%s", out)
	}

	list, lres := r.call("tabs", `{"action":"list"}`)
	if lres == nil || lres.Error == nil || lres.Error.Code != vault.CodeOutputWithheld {
		t.Errorf("the list of tabs after the value became known is not withheld:\n%s", list)
	}
	// One strike for each tab that held the value: the plain page (its address) and the search
	// page (its address and its text). The tab with the other list is none.
	sec11Strikes(t, r, sec12Name, 2, "after the tabs from before the value were listed")
	snap, _ := r.call("snapshot", `{}`)
	read, _ := r.call("read", `{"format":"text"}`)
	_, ares := r.call("tabs", `{"action":"list"}`)
	again := r.a.Render(ares, tools.ModeJSON)
	all := list + "\n" + snap + "\n" + read + "\n" + again
	if strings.Contains(all, sec12Label) {
		t.Errorf("an address or a text written before the value was known is labelled:\n%s", sec12Around(all, sec12Label))
	}
	if strings.Contains(all, fmt.Sprint(sec12Base("hit")+1)) {
		t.Errorf("a tab that held the value is still shown:\n%s", sec12Around(all, fmt.Sprint(sec12Base("hit")+1)))
	}
	// The tab whose list does not hold the value is listed as it was, and read as ever.
	want := "sec13/plain?g=" + miss
	if !strings.Contains(before, want) || !strings.Contains(again, want) {
		t.Errorf("the tab whose address does not hold the value is not listed as written:\nbefore:\n%s\nafter:\n%s", before, again)
	}
	if strings.Contains(again, "sec13/search") || strings.Contains(again, `"id":"t2"`) {
		t.Errorf("the tabs that held the value are not closed:\n%s", again)
	}
	if txt := r.must("read", `{"format":"text"}`); !strings.Contains(txt, "plain") {
		t.Errorf("the tab whose address does not hold the value is not read:\n%s", txt)
	}
	sec11Strikes(t, r, sec12Name, 2, "after everything was read again")
}
