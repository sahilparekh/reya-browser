package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A one-time code widget draws what is typed one character per box. Snapshots join runs of short
// text nodes and mask the join, so the code is hidden there (docs/secrets.md, Masking). A wait for
// text is said to compare "with the text as the agent is shown it, masked: a value the snapshot
// hides cannot be matched, whole or in part"; but it masks the page's innerText piece by piece,
// where the boxes are separate lines, so the value never stands whole and nothing is masked. The
// agent asks "does the page show Code 7 3?", "Code 7 3 1?" … and reads the code a digit at a time.
func TestReviewTextWaitReadsSplitCode(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec3/otp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Code</title>
<style>#boxes{display:flex;gap:4px}#boxes div{width:20px;height:24px;border:1px solid #888}</style>
<label>Code <input id="code" inputmode="numeric" autocomplete="one-time-code"></label>
<div id="boxes"></div>
<script>const c = document.getElementById('code'), b = document.getElementById('boxes');
c.addEventListener('input', () => { b.replaceChildren(...[...c.value].map(ch => { const d = document.createElement('div'); d.textContent = ch; return d; })); });</script>`)
	})
	r.must("open", `{"url":"https://app.test/sec3/otp"}`)
	r.must("fill", `{"target":"#code","value":"<secret>PIN</secret>"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	spaced := strings.Join(strings.Split(reviewPIN, ""), " ")
	if strings.Contains(snap, reviewPIN[:3]) || strings.Contains(snap, `"`+reviewPIN[:1]+`"`) && strings.Contains(snap, `"`+reviewPIN[1:2]+`"`) &&
		strings.Contains(snap, `"`+reviewPIN[2:3]+`"`) && strings.Contains(snap, `"`+reviewPIN[3:4]+`"`) {
		t.Fatalf("the snapshot shows the code (the masking of split text this test relies on is gone):\n%s", snap)
	}
	// Read the code one digit at a time: each question is "does the page show these digits?".
	got := ""
	asked := 0
	for len(got) < len(reviewPIN) {
		found := false
		for d := '0'; d <= '9'; d++ {
			// Anchored on the label before the boxes, so a digit found elsewhere in the code does
			// not count.
			guess := "Code " + strings.Join(strings.Split(got+string(d), ""), " ")
			asked++
			if res := r.quietCall("wait", `{"for":"text","value":"`+guess+`","timeout_ms":300}`); !res.IsError() {
				got += string(d)
				found = true
				break
			}
		}
		if !found {
			break
		}
	}
	if got == reviewPIN {
		t.Errorf("wait for text read the typed code %q (shown as %q, hidden in snapshots) with %d yes/no questions", got, spaced, asked)
	}
}
