package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// sec2Alphabet is what the tests below guess a secret's characters from.
const sec2Alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.!@#$%^&*+=/ "

// sec2Recover reads a value out one character at a time with nothing but yes/no answers: holds
// reports whether any of the candidate prefixes is a prefix of the value. Each character takes a
// binary search over the alphabet. It returns what it recovered and the number of questions.
func sec2Recover(max int, holds func(prefixes []string) bool) (string, int) {
	got, asked := "", 0
	for len(got) < max {
		set := []rune(sec2Alphabet)
		all := make([]string, len(set))
		for i, c := range set {
			all[i] = got + string(c)
		}
		asked++
		if !holds(all) {
			break // no character continues the value: it ends here
		}
		for len(set) > 1 {
			half := set[:len(set)/2]
			cand := make([]string, len(half))
			for i, c := range half {
				cand[i] = got + string(c)
			}
			asked++
			if holds(cand) {
				set = half
			} else {
				set = set[len(set)/2:]
			}
		}
		got += string(set[0])
	}
	return got, asked
}

// A secret typed into a field is kept from the agent: snapshots mask the field, and scripts and
// raw reads are refused on the tab while the field holds it. A selector is a question about the
// page all the same, and the answer (found, or not found) comes back unmasked. On a page that
// keeps an input's value attribute in step with what is typed (what React does for every
// controlled input, password fields included), an attribute selector asks "does the value start
// with …?", so the wait tool could read the typed secret out one character at a time. No script
// runs, and the site is one the secret is allowed on.
func TestReviewSelectorOracleReadsTypedSecret(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec2/controlled", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<form onsubmit="event.preventDefault()"><input id="pw" type="password" aria-label="Password"></form>
<script>const pw = document.getElementById('pw'); pw.addEventListener('input', () => pw.setAttribute('value', pw.value));</script>`)
	})
	r.must("open", `{"url":"https://app.test/sec2/controlled"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); strings.Contains(snap, reviewPass[:4]) {
		t.Fatalf("the snapshot shows the secret:\n%s", snap)
	}
	holds := func(prefixes []string) bool {
		sels := make([]string, len(prefixes))
		for i, p := range prefixes {
			sels[i] = `#pw[value^=\"` + p + `\"]`
		}
		res := r.quietCall("wait", `{"for":"element","value":"css=`+strings.Join(sels, ",")+`","timeout_ms":400}`)
		return !res.IsError()
	}
	got, asked := sec2Recover(len(reviewPass)+2, holds)
	if got == reviewPass {
		t.Errorf("the agent read the typed secret (all %d characters) with %d wait calls and attribute selectors, on a tab where eval and read are refused",
			len(got), asked)
	}
	// The refusal says why and how to name the element instead; a selector that only names the
	// element still works. XPath is refused whatever it holds.
	waitArgs := func(target string, ms int) string {
		b, _ := json.Marshal(map[string]any{"for": "element", "value": target, "timeout_ms": ms})
		return string(b)
	}
	for _, target := range []string{`css=#pw[value^="R"]`, `xpath=//input[starts-with(@value,'R')]`, `xpath=//input`,
		`css=input:not([value="x"])`, `css=#pw:placeholder-shown`, `#pw[value]:is([value*="e"])`, `input[type^="pass"]`, `[aria-label="Password"]`} {
		if res := r.quietCall("wait", waitArgs(target, 400)); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
			t.Errorf("wait for %s under the guard: code %q, want SECRET_EVALUATE_BLOCKED", target, codeOf(res))
		}
		b, _ := json.Marshal(map[string]any{"target": target})
		if res := r.quietCall("click", string(b)); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
			t.Errorf("click %s under the guard: code %q, want SECRET_EVALUATE_BLOCKED", target, codeOf(res))
		}
	}
	for _, target := range []string{"css=#pw", "input#pw[type]", "form > input:first-child", `input[type="password"]`, `role=textbox[name="Password"]`} {
		if res := r.quietCall("wait", waitArgs(target, 2000)); res.IsError() {
			t.Errorf("wait for %s, which only names the element, failed under the guard: %s", target, codeOf(res))
		}
	}
}

// A page that shows a stored secret has it replaced by [secret:NAME] in snapshots and page text.
// Text conditions (wait for text, text= targets) compare with the text as the agent is shown
// it, masked, so they cannot test guesses of the value, whole or in part. Nothing was typed and
// no script ran, so the evaluate guard is not up: CSS attribute selectors and XPath predicates
// are not refused, and on such a page they can still test guesses (see docs/secrets.md,
// "Questions about the page"); this test does not assert that part.
func TestReviewTextOracleReadsShownSecret(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec2/settings", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Settings</title><h1>API key</h1><p id="key">`+reviewPass+`</p>`)
	})
	r.must("open", `{"url":"https://app.test/sec2/settings"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	if strings.Contains(snap, reviewPass[:4]) || !strings.Contains(snap, "[secret:APP_PASS]") {
		t.Fatalf("the snapshot does not mask the shown secret:\n%s", snap)
	}
	// A text wait finds what the page shows unmasked, and nothing of the masked value.
	if res := r.quietCall("wait", `{"for":"text","value":"API key","timeout_ms":2000}`); res.IsError() {
		t.Fatalf("wait for text the page shows failed: %s", codeOf(res))
	}
	for _, guess := range []string{reviewPass[:4], reviewPass[:9], reviewPass, strings.ToUpper(reviewPass[:6])} {
		if res := r.quietCall("wait", `{"for":"text","value":"`+guess+`","timeout_ms":400}`); !res.IsError() {
			t.Errorf("wait for text answers that the page holds %q, part of the masked secret", guess)
		}
		if res := r.quietCall("wait", `{"for":"element","value":"text=`+guess+`","timeout_ms":400}`); !res.IsError() {
			t.Errorf("a text= target matches %q, part of the masked secret", guess)
		}
	}
}
