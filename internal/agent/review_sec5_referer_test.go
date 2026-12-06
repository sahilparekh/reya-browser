package agent

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// A GET form puts the typed value in the next page's address. A page that sends its full
// address as the referrer (Referrer-Policy unsafe-url or no-referrer-when-downgrade, both
// common on sites that want full referrers in their analytics) hands that address to the next
// site the tab goes to, in the Referer header and in document.referrer. The request hook reads
// headers too, so that site is covered (and the tab that went there is covered anyway).

func sec5RefPages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /sec5/search", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Key</title>
<form action="/sec5/result"><input id="key" name="k" type="text" aria-label="Key"><button>Go</button></form>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec5/result", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer-when-downgrade")
		html(w, `<!doctype html><meta charset="utf-8"><title>Result</title><p>Saved</p>
<a id="partner" href="https://evil.test/sec5/partner">Our partner</a>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec5/partner", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><title>Partner</title><p>Partner page</p>`)
	})
}

func TestReviewRefererCarriesSecretToCoveredSite(t *testing.T) {
	r := startRig(t)
	sec5RefPages(r)
	r.must("open", `{"url":"https://app.test/sec5/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	r.must("click", `{"target":"#partner"}`)
	waitSnapshot(r, "Partner page", 10*time.Second)
	evalRefused(t, r, "on the site the referrer went to",
		`{"expression":"decodeURIComponent(document.referrer).split('').reverse().join('')"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec5/partner"}`)
	evalRefused(t, r, "in a new tab on the site the referrer went to", `{"expression":"1"}`)
}
