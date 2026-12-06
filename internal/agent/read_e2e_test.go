package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// readPages adds the pages the read tests use to the rig's site.
func readPages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		})
	}
	// The secret is shown split by markup, so only a reader that joins the text sees it whole.
	split := reviewPass[:7] + "<b>" + reviewPass[7:15] + "</b><span>" + reviewPass[15:] + "</span>"
	page("/read/article", `<!doctype html><meta charset="utf-8"><title>Read me</title>
<nav><a href="/a">Home</a> <a href="/b">Pricing</a></nav>
<main><h1>Quarterly report</h1>
<p>Revenue grew in every region this quarter, led by strong demand for the new product line and a
steady pipeline of renewals. The team expects the trend to continue into next year as well.</p>
<p>Key: `+split+`</p>
<div style="display:none">HIDDEN-DISPLAY</div><div hidden>HIDDEN-ATTR</div><p aria-hidden="true">HIDDEN-ARIA</p>
<p style="visibility:hidden">HIDDEN-VIS</p>
<p><a href="/details?id=7">Read the details</a></p>
<input value="FIELD-VALUE" aria-label="Notes"></main>`)
	// Shows only the start of the secret, split by markup: a fragment of a typed value.
	page("/read/fragment", `<!doctype html><meta charset="utf-8"><title>Fragment</title>
<p>Started with `+reviewPass[:6]+`<i>`+reviewPass[6:12]+`</i> and then more text</p>`)
}

// read returns markdown converted from the rendered page: the main content with absolute links,
// no hidden content, no form values, and the secret masked even when markup splits it.
func TestReadMarkdownLeavesHiddenAndSecretsOut(t *testing.T) {
	r := startRig(t)
	readPages(r)
	r.must("open", `{"url":"https://app.test/read/article"}`)
	for _, args := range []string{`{}`, `{"format":"text"}`, `{"format":"links"}`, `{"target":"main"}`} {
		text, res := r.call("read", args)
		if res.IsError() {
			t.Fatalf("read %s:\n%s", args, text)
		}
		for _, bad := range []string{"HIDDEN-", "FIELD-VALUE", reviewPass, reviewPass[:7] + reviewPass[7:15]} {
			if strings.Contains(text, bad) {
				t.Errorf("read %s shows %q:\n%s", args, bad, text)
			}
		}
		switch args {
		case `{}`:
			if !strings.Contains(text, "# Quarterly report") || !strings.Contains(text, "[Read the details](https://app.test/details?id=7)") ||
				!strings.Contains(text, "secret:APP_PASS") || strings.Contains(text, "Pricing") {
				t.Errorf("markdown:\n%s", text)
			}
		case `{"format":"text"}`:
			if !strings.Contains(text, "Revenue grew") || strings.Contains(text, "](") {
				t.Errorf("text:\n%s", text)
			}
		case `{"format":"links"}`:
			if !strings.Contains(text, "Read the details → https://app.test/details?id=7") || !strings.Contains(text, "Pricing → https://app.test/b") {
				t.Errorf("links:\n%s", text)
			}
		}
	}
	// A small budget cuts the output and says so.
	text, res := r.call("read", `{"max_tokens":20}`)
	if res.IsError() || !strings.Contains(text, "truncated") {
		t.Errorf("budget:\n%s", text)
	}
}

// A piece of a secret typed in the session that another page shows is read as the page wrote
// it: only whole values are masked, and nothing reacts to part of one (a label on a start
// would tell an agent that writes the page how a stored value begins). That a site can show
// part of a value is a limit the documentation states.
func TestReadDoesNotReactToAPieceOfATypedSecret(t *testing.T) {
	r := startRig(t)
	readPages(r)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("open", `{"url":"https://app.test/read/fragment"}`)
	for _, args := range []string{`{}`, `{"format":"text"}`} {
		text := r.must("read", args)
		if strings.Contains(text, "[secret") || strings.Contains(text, "withheld") || strings.Contains(text, reviewPass) {
			t.Errorf("read %s reacted to a start of the typed secret:\n%s", args, text)
		}
		if !strings.Contains(text, "Started with") || !strings.Contains(text, "and then more text") {
			t.Errorf("read %s:\n%s", args, text)
		}
	}
	noStrikes(t, r, "a page that shows a start of the value")
}
