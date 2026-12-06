package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A secret typed across a row of single-character code boxes is one value held by several
// fields, and each box is locked on its own. A fill that replaces one box's whole value is
// allowed (it is that box's whole value), but for the code it is an edit of one character: after
// the first and the last box are filled with other characters, the boxes hold the code with both
// ends changed, which neither the whole-value masker nor the first-four / last-four fragment
// masker recognises. The widget joins the boxes into the field it submits (here a GET form, so
// the next page's address shows it).

func sec8CodeBoxPages(r *rig) {
	r.svcSite.HandleFunc("app.test", "GET /sec8/code", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		boxes := ""
		for i := 0; i < len(reviewPIN); i++ {
			ac := ""
			if i == 0 {
				ac = ` autocomplete="one-time-code"`
			}
			boxes += fmt.Sprintf(`<input id="c%d" aria-label="Digit %d" maxlength="1" inputmode="numeric"%s>`, i, i+1, ac)
		}
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Code</title>
<form id="f" action="/sec8/code-done"><fieldset><legend>Code</legend>`+boxes+`</fieldset>
<input type="hidden" name="code" id="code"><button id="go">Verify</button></form>
<script>var bs=[].slice.call(document.querySelectorAll('fieldset input')),h=document.getElementById('code');
function join(){h.value=bs.map(function(b){return b.value}).join('')}
bs.forEach(function(b,i){b.addEventListener('input',function(){join();if(b.value.length>=1&&bs[i+1])bs[i+1].focus()})});
document.getElementById('f').addEventListener('submit',join);</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec8/code-done", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Checked</title><p>Checked</p>`)
	})
}

func TestReviewCodeBoxEndsReplacedEscapeMasking(t *testing.T) {
	r := startRig(t)
	sec8CodeBoxPages(r)
	r.must("open", `{"url":"https://app.test/sec8/code"}`)
	r.must("fill", `{"target":"#c0","value":"<secret>PIN</secret>"}`)
	last := fmt.Sprintf("#c%d", len(reviewPIN)-1)
	// Each is a whole-value fill of one box, but for the code an edit of one character.
	mustRefuseEdit(t, r, "a plain fill of the first box", "fill", `{"target":"#c0","value":"0"}`)
	mustRefuseEdit(t, r, "a plain fill of the last box", "fill", `{"target":"`+last+`","value":"0"}`)
	mustRefuseEdit(t, r, "an empty fill of a middle box", "fill", `{"target":"#c3","value":""}`)
	mustRefuseEdit(t, r, "a secret from a middle box", "fill", `{"target":"#c3","value":"<secret>PIN</secret>"}`)
	mustRefuseEdit(t, r, "keys in a box", "act", `{"action":"press","target":"`+last+`","keys":"Backspace"}`)
	r.must("click", `{"target":"#go"}`)
	waitSnapshot(r, "Checked", 10*time.Second)
	inner := reviewPIN[1 : len(reviewPIN)-1]
	out := r.must("tabs", `{"action":"list"}`) + r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
	r.outMu.Lock()
	out += r.out.String()
	r.outMu.Unlock()
	if strings.Contains(out, inner) {
		t.Errorf("the code's inner digits (%s) are shown:\n%s", inner, out)
	}
}
