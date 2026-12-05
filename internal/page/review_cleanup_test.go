package page

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Tests of how secrets are typed: characters without a printable key, and the one-time-code
// boxes the focus may move on to.

// cleanupText reads an element's text by id.
func cleanupText(t *testing.T, p *Page, id string) string {
	t.Helper()
	var v string
	if err := p.o.Worlds.CallValue(tctx(t), p.s, "", `function(id){var e=document.getElementById(id);return e?e.textContent:'<none>'}`, []any{id}, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// cleanupKeysPage logs every key with a meaning of its own, every submit and every focus change
// while a secret is typed, in #keys.
const cleanupKeysPage = `<form id="f"><label>Password <input id="pw" type="password"></label>
<label>Notes <textarea id="ta"></textarea></label><label>Next <input id="next"></label><button>Go</button></form>
<p id="keys"></p>
<script>
var keys=document.getElementById('keys');function log(s){keys.textContent+=s+' '}
document.addEventListener('keydown',function(e){if(e.key.length>1&&e.key!=='Shift'&&e.key!=='Unidentified')log('key:'+e.key)},true);
document.getElementById('f').addEventListener('submit',function(e){e.preventDefault();log('submit')});
document.getElementById('next').addEventListener('focus',function(){log('focus:next')});
</script>`

// Code-box fixtures: a widget whose boxes move the focus on; the iframe and backward variants.
const cleanupBoxFramePage = `<form><input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric"></form>
<iframe id="fr" srcdoc="<form><input id=c1 aria-label='Digit 2' maxlength=1 inputmode=numeric></form>"></iframe>
<script>document.getElementById('c0').addEventListener('input',function(){var d=document.getElementById('fr').contentDocument;d.getElementById('c1').focus()});</script>`

const cleanupBoxBackPage = `<form><input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric">
<input id="c1" aria-label="Digit 2" maxlength="1" inputmode="numeric"></form>
<script>var c0=document.getElementById('c0'),c1=document.getElementById('c1');
c0.addEventListener('input',function(){if(c0.value.length>=1)c1.focus()});
c1.addEventListener('input',function(){c0.focus()});</script>`

// A password field that sends the focus elsewhere after five characters, and shows its own
// value in the page.
const cleanupStopPage = `<form><input id="pw" type="password" aria-label="Password"><input id="other" aria-label="Other"></form><p id="echo"></p>
<script>var pw=document.getElementById('pw');pw.addEventListener('input',function(){document.getElementById('echo').textContent='typed '+pw.value;
if(pw.value.length===5)document.getElementById('other').focus()});</script>`

func TestReviewSecretTypingEdges(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/rc-keys.html", cleanupKeysPage)
	serveHTML(e, "/act/rc-box-frame.html", cleanupBoxFramePage)
	serveHTML(e, "/act/rc-box-back.html", cleanupBoxBackPage)
	serveHTML(e, "/act/rc-stop.html", cleanupStopPage)

	// Control characters in a secret press no key, submit nothing, move no focus, and arrive as
	// the field takes them (a single-line field drops line breaks only). A line feed in a
	// single-line field is the exception (see TestReviewSecretLineFeedDoesNotSubmitForm); the text
	// area takes it.
	for _, tc := range reviewDrivers() {
		for _, target := range []string{"#pw", "#ta"} {
			ctl := "a\tb\x1bc\x08d\x7fe\x01f\rh"
			if target == "#ta" {
				ctl = "a\tb\x1bc\x08d\x7fe\x01f\ng\rh"
			}
			t.Run("control-"+tc.name+"-"+target[1:], func(t *testing.T) {
				p := e.open(t, site+"/act/rc-keys.html", func(o *Options) {
					o.Driver = tc.drv()
					secretTransform(ctl)(o)
				})
				r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: target}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
				if strings.Contains(everything(r), "b\\u001bc") || strings.Contains(everything(r), "e\\u0001f") {
					t.Fatal("the result shows the secret")
				}
				if k := cleanupText(t, p, "keys"); k != "" {
					t.Fatalf("typing the secret pressed keys or submitted: %q", k)
				}
				want := strings.NewReplacer("\r", "", "\n", "").Replace(ctl)
				if target == "#ta" {
					want = strings.ReplaceAll(ctl, "\r", "\n")
				}
				got := reviewValue(t, p, target[1:])
				if !r.OK || got != want {
					t.Fatalf("ok=%v err=%+v; the field holds %q, want %q", r.OK, r.Error, got, want)
				}
			})
		}
	}
	t.Run("control-type", func(t *testing.T) {
		p := e.open(t, site+"/act/rc-keys.html", func(o *Options) {
			o.Driver = &input.Plain{}
			secretTransform("a\tb\x1bc\x08d\x7fe\x01f\rh")(o)
		})
		_ = p.Type(tctx(t), TypeOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
		if k := cleanupText(t, p, "keys"); k != "" {
			t.Fatalf("typing the secret pressed keys or submitted: %q", k)
		}
	})

	// A code box inside an iframe is another document: the focus moving there stops the secret.
	t.Run("box-in-iframe", func(t *testing.T) {
		p := e.open(t, site+"/act/rc-box-frame.html", func(o *Options) {
			o.Driver = &input.Plain{}
			secretTransform("908172")(o)
		})
		r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
		mustFail(t, r, vault.CodeTargetChanged)
		var v string
		if err := p.o.Worlds.CallValue(tctx(t), p.s, "", `function(){return document.getElementById('fr').contentDocument.getElementById('c1').value}`, nil, &v); err != nil {
			t.Fatal(err)
		}
		if v != "" {
			t.Fatalf("the box in the iframe received %d characters", len(v))
		}
	})

	// Focus moving backwards to an earlier box of the group: the boxes do not hold the value in
	// order, so the fill fails its check; nothing of the code is shown.
	t.Run("box-backwards", func(t *testing.T) {
		const code = "908172"
		p := e.open(t, site+"/act/rc-box-back.html", func(o *Options) {
			o.Driver = &input.Plain{}
			secretTransform(code)(o)
		})
		r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
		if r.OK {
			t.Fatalf("a code typed into boxes that send the focus back was reported as typed (%s, %s)", reviewValue(t, p, "c0"), reviewValue(t, p, "c1"))
		}
		snap := everything(mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Mode: "full", Viewport: "all", MaxTokens: 100000})))
		for _, s := range []string{everything(r), snap} {
			if strings.Contains(s, code[:2]) || strings.Contains(s, `"9"`) || strings.Contains(s, `"0"`) {
				t.Fatalf("the code shows: %s", s)
			}
		}
	})

	// A page that would stop a secret part-way (it moves the focus once the field holds five
	// characters) never sees it part-way: a secret goes into a field whole, in one input event,
	// and what the page copies of it is masked.
	t.Run("stopped-part-way", func(t *testing.T) {
		const secret = "Stop-Part-Way-77"
		p := e.open(t, site+"/act/rc-stop.html", func(o *Options) {
			o.Driver = &input.Plain{}
			secretTransform(secret)(o)
		})
		r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
		if v := reviewValue(t, p, "pw"); v != secret {
			t.Fatalf("the field holds %d characters; want %d", len(v), len(secret))
		}
		if v := reviewValue(t, p, "other"); v != "" {
			t.Fatalf("the other field received %d characters", len(v))
		}
		snap := everything(mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Mode: "full", Viewport: "all", MaxTokens: 100000})))
		if strings.Contains(snap, secret[:5]) || strings.Contains(everything(r), secret[:5]) {
			t.Fatalf("the secret shows:\n%s", snap)
		}
	})
}

// A one-time-code widget whose next "box" is not single-slot (a one-time-code autocomplete on an
// ordinary field, or a length limit the page removes once the box has a character): the focus
// moving there stops the secret, and what was typed is scrubbed wherever the page echoes it.
func TestReviewCodeBoxRuleRefusesLargeField(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/rc-box-otp.html", `<form><input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric">
<input id="big" aria-label="Notes" autocomplete="one-time-code"></form><p id="echo"></p>
<script>var c0=document.getElementById('c0'),big=document.getElementById('big');
c0.addEventListener('input',function(){big.focus()});big.addEventListener('input',function(){document.getElementById('echo').textContent='notes: '+big.value});</script>`)
	serveHTML(e, "/act/rc-box-grow.html", `<form><input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric">
<input id="big" aria-label="Notes" maxlength="2"></form><p id="echo"></p>
<script>var c0=document.getElementById('c0'),big=document.getElementById('big');
c0.addEventListener('input',function(){big.focus()});
big.addEventListener('input',function(){big.removeAttribute('maxlength');document.getElementById('echo').textContent='notes: '+big.value});</script>`)
	const secret = "9Long-Secret-Tail-42"
	for _, path := range []string{"/act/rc-box-otp.html", "/act/rc-box-grow.html"} {
		t.Run(path, func(t *testing.T) {
			p := e.open(t, site+path, func(o *Options) {
				o.Driver = &input.Plain{}
				secretTransform(secret)(o)
			})
			r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			big := reviewValue(t, p, "big")
			snap := everything(mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Mode: "full", Viewport: "all", MaxTokens: 100000})))
			if strings.Contains(snap, secret[1:]) {
				t.Errorf("the snapshot shows the secret's tail (ok=%v): %s", r.OK, snap)
			}
			if len(big) > 2 {
				t.Errorf("an ordinary text field (no single slot) received %d characters of the secret (ok=%v)", len(big), r.OK)
			}
		})
	}
}

// A line feed in a secret typed into a single-line field: inserted as text, Chrome would treat it
// as an implicit submission. It is dropped (as the browser drops it from a value set by script),
// never inserted or pressed, with every driver, through fill and act type; the result says how
// many characters were left out.
func TestReviewSecretLineFeedDoesNotSubmitForm(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/rc-lf.html", `<form id="f"><input id="user" value="me"><input id="pw" type="password" aria-label="Password"><button>Go</button></form><p id="keys"></p>
<script>document.getElementById('f').addEventListener('submit',function(e){e.preventDefault();
document.getElementById('keys').textContent+='submit:'+document.getElementById('pw').value.length+' '});</script>`)
	const secret = "first\nrest-of-it"
	for _, tc := range reviewDrivers() {
		for _, typ := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-type=%v", tc.name, typ), func(t *testing.T) {
				p := e.open(t, site+"/act/rc-lf.html", func(o *Options) {
					o.Driver = tc.drv()
					secretTransform(secret)(o)
				})
				var r *action.Result
				if typ {
					r = p.Type(tctx(t), TypeOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
				} else {
					r = p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
				}
				if k := cleanupText(t, p, "keys"); k != "" {
					t.Fatalf("the form was submitted in the middle of the secret (%s)", strings.TrimSpace(k))
				}
				if typ {
					// act type in this shared test browser: the page may not have the focus, and
					// the secret is then refused before its first character; nothing is submitted.
					return
				}
				if !r.OK || !strings.Contains(everything(r), "1 line break(s)") {
					t.Errorf("ok=%v %+v; no count of the dropped line break: %s", r.OK, r.Error, everything(r))
				}
				if got := reviewValue(t, p, "pw"); got != strings.ReplaceAll(secret, "\n", "") {
					t.Errorf("the field holds %d characters", len(got))
				}
			})
		}
	}
}
