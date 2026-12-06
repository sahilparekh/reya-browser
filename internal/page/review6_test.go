package page

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/input"
)

// review6: what of a typed secret a page can put in front of the agent.

// review6Secret is a password typed in these tests (24 characters).
const review6Secret = "Qx7-Lm4-Rt9-Wz2-Kp5-Vb8!"

// snapshotAll returns everything a full snapshot of the page gives the agent.
func snapshotAll(t *testing.T, p *Page) string {
	t.Helper()
	return everything(mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Mode: "full", Viewport: "all", MaxTokens: 100000})))
}

// pieces returns the parts of secret of at least min characters that s contains, longest
// first, after dropping s's spaces and line breaks (text a page shows piece by piece comes out
// of the snapshot on separate lines).
func pieces(s, secret string, min int) []string {
	flat := strings.NewReplacer(" ", "", "\n", "", "\\n", "", "text:", "", `"`, "").Replace(s)
	var out []string
	for n := len(secret); n >= min; n-- {
		for i := 0; i+n <= len(secret); i++ {
			if strings.Contains(flat, secret[i:i+n]) {
				return append(out, secret[i:i+n])
			}
		}
	}
	return out
}

// A page that shows the last characters of what was typed (as card and account forms do) shows
// them in the snapshot as it wrote them: only whole values are masked. Hiding the starts and
// ends of a typed secret, as was once done, told an agent whose text a page repeats how the
// value begins and ends (it could list every guess at four characters and read the labels), so
// nothing reacts to part of a value any more. That a site can show part of a value is a limit
// the documentation states; the whole value is never shown.
func TestReviewSecretSuffixEchoShown(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/r6-tail.html", `<form><input id="pw" type="password" aria-label="Password"></form><p id="hint">ends in: -</p>
<script>document.getElementById('pw').addEventListener('input',function(e){document.getElementById('hint').textContent='ends in: '+e.target.value.slice(-6)})</script>`)
	p := e.open(t, site+"/act/r6-tail.html", func(o *Options) {
		o.Driver = &input.Plain{}
		secretTransform(review6Secret)(o)
	})
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
	snap := snapshotAll(t, p)
	if !strings.Contains(snap, "ends in: "+review6Secret[len(review6Secret)-6:]) || strings.Contains(snap, "[secret") {
		t.Errorf("the snapshot reacted to the last 6 characters of the secret: %s", snap)
	}
	if strings.Contains(snap, review6Secret) {
		t.Errorf("the snapshot shows the whole secret: %s", snap)
	}
}

// A group of 12 boxes of two characters each, with a widget that shows each box's characters in a
// display element of its own: a 24-character password must not be typed across the boxes (pieces
// that short are never scrubbed). Only one-time codes go into rows of single-character boxes.
func TestReviewCodeBoxesEchoPasswordInPairs(t *testing.T) {
	e := newEnv(t)
	var boxes strings.Builder
	for i := 0; i < 12; i++ {
		boxes.WriteString(`<input maxlength="2" aria-label="Part">`)
	}
	serveHTML(e, "/act/r6-pairs.html", `<form><div id="g">`+boxes.String()+`</div></form><div id="show"></div>
<script>var bs=[].slice.call(document.querySelectorAll('#g input')),show=document.getElementById('show');
bs.forEach(function(b,i){b.id='b'+i;var d=document.createElement('p');d.id='d'+i;d.textContent='-';show.appendChild(d);
b.addEventListener('input',function(){d.textContent=b.value||'-';if(b.value.length>=2&&bs[i+1])bs[i+1].focus()})});</script>`)
	p := e.open(t, site+"/act/r6-pairs.html", func(o *Options) {
		o.Driver = &input.Plain{}
		secretTransform(review6Secret)(o)
	})
	r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#b0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
	snap := snapshotAll(t, p)
	if got := pieces(snap, review6Secret, 6); len(got) > 0 {
		t.Errorf("the snapshot shows %q of the secret, two characters at a time (fill ok=%v): %s", got[0], r.OK, snap)
	}
}
