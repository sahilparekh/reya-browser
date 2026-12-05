package page

import (
	"context"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// reviewDrivers are the drivers a session can run a page with.
func reviewDrivers() []struct {
	name string
	drv  func() input.Driver
} {
	return []struct {
		name string
		drv  func() input.Driver
	}{
		{"plain", func() input.Driver { return &input.Plain{} }},
		{"off", func() input.Driver { return input.NewHuman(input.HumanOptions{Mode: input.ModeOff, Seed: 3}) }},
		{"fast", func() input.Driver { return input.NewHuman(input.HumanOptions{Mode: input.ModeFast, Seed: 3}) }},
	}
}

// secretTransform hands out one secret for every fill.
func secretTransform(secret string) func(o *Options) {
	return func(o *Options) {
		o.TextTransform = func(context.Context, FieldContext, string) ([]Segment, error) {
			return []Segment{{Text: secret, Secret: true, Name: "pw"}}, nil
		}
	}
}

// fieldValue reads an element's value by id.
func reviewValue(t *testing.T, p *Page, id string) string {
	t.Helper()
	var v string
	if err := p.o.Worlds.CallValue(tctx(t), p.s, "", `function(id){var e=document.getElementById(id);return e?e.value:'<none>'}`, []any{id}, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

const reviewLoginPage = `<form id="f"><label>User <input id="user" value="me"></label>
<label>Password <input id="pw" type="password"></label><button>Sign in</button></form>
<output id="log">[]</output>
<script>
var submits=[];
document.getElementById('f').addEventListener('submit',function(e){e.preventDefault();
submits.push(document.getElementById('pw').value.length);
document.getElementById('log').textContent=JSON.stringify([{type:'submit',n:submits.length,len:submits[0]}])});
</script>`

// A secret that holds characters with no key on the US map (accents, the
// euro sign, an emoji, a combining mark) is typed exactly, with every
// driver, and nothing of it shows in the result.
func TestReviewSecretNonASCIIArrivesExactly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-login.html", reviewLoginPage)
	const secret = "pä€ss😀wórd-ÆØ"
	for _, tc := range reviewDrivers() {
		t.Run(tc.name, func(t *testing.T) {
			p := e.open(t, site+"/act/review-login.html", func(o *Options) {
				o.Driver = tc.drv()
				secretTransform(secret)(o)
			})
			r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
			if got := reviewValue(t, p, "pw"); got != secret {
				t.Fatalf("the field holds %d runes; want the secret's %d", len([]rune(got)), len([]rune(secret)))
			}
			if s := everything(r); strings.Contains(s, secret) || strings.Contains(s, "€ss") {
				t.Fatal("the result shows the secret")
			}
			if findLog(pageLog(t, p, p.s, ""), "submit", "") != nil {
				t.Fatal("the form was submitted while the secret was typed")
			}
		})
	}
}

// A secret holding a carriage return (a value pasted from a Windows file,
// or a password that really has one) must not submit the form half-way:
// "\r" is on the key map as Enter, so typing the secret key by key presses
// Enter in the middle of it and the page receives a login attempt with the
// first part of the password. The previous whole-text insertion never
// pressed a key.
func TestReviewSecretCarriageReturnNotSubmitted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-login.html", reviewLoginPage)
	const secret = "half\rrest"
	for _, tc := range reviewDrivers() {
		t.Run(tc.name, func(t *testing.T) {
			p := e.open(t, site+"/act/review-login.html", func(o *Options) {
				o.Driver = tc.drv()
				secretTransform(secret)(o)
			})
			_ = p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			if l := findLog(pageLog(t, p, p.s, ""), "submit", ""); l != nil {
				t.Fatalf("the form was submitted in the middle of the secret (%v characters of it in the field at the time)", l["len"])
			}
		})
	}
}

// The same through act type: the secret is no longer inserted whole.
func TestReviewSecretCarriageReturnNotSubmittedType(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-login.html", reviewLoginPage)
	p := e.open(t, site+"/act/review-login.html", func(o *Options) {
		o.Driver = &input.Plain{}
		secretTransform("half\rrest")(o)
	})
	_ = p.Type(tctx(t), TypeOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
	if l := findLog(pageLog(t, p, p.s, ""), "submit", ""); l != nil {
		t.Fatalf("the form was submitted in the middle of the secret (%v characters of it in the field at the time)", l["len"])
	}
}

// otpBoxesPage is the common one-time-code widget: six one-character
// boxes, each moving the focus to the next once it holds a character.
const otpBoxesPage = `<form id="f"><fieldset><legend>Code</legend>
<input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric" autocomplete="one-time-code">
<input id="c1" aria-label="Digit 2" maxlength="1" inputmode="numeric">
<input id="c2" aria-label="Digit 3" maxlength="1" inputmode="numeric">
<input id="c3" aria-label="Digit 4" maxlength="1" inputmode="numeric">
<input id="c4" aria-label="Digit 5" maxlength="1" inputmode="numeric">
<input id="c5" aria-label="Digit 6" maxlength="1" inputmode="numeric"></fieldset></form>
<script>
var bs=[].slice.call(document.querySelectorAll('input'));
bs.forEach(function(b,i){b.addEventListener('input',function(){if(b.value.length>=1&&bs[i+1])bs[i+1].focus()})});
</script>`

func otpValues(t *testing.T, p *Page) string {
	t.Helper()
	var v string
	if err := p.o.Worlds.CallValue(tctx(t), p.s, "", `function(){return [].map.call(document.querySelectorAll('input'),function(b){return b.value||'_'}).join('')}`, nil, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A plain one-time code typed into the first of six auto-advancing boxes
// is spread over them, with a notice; this is what agents rely on.
func TestReviewOTPBoxesPlainCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-otp.html", otpBoxesPage)
	for _, tc := range reviewDrivers() {
		t.Run(tc.name, func(t *testing.T) {
			p := e.open(t, site+"/act/review-otp.html", func(o *Options) { o.Driver = tc.drv() })
			r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "123456", Common: Common{Observe: "none"}}))
			if got := otpValues(t, p); got != "123456" {
				t.Fatalf("boxes = %s", got)
			}
			if !strings.Contains(everything(r), "value_split") {
				t.Errorf("no value_split notice: %s", everything(r))
			}
		})
	}
}

// A one-time code that comes from a secret, into the same widget: the
// per-character re-check sees the focus on the next box after the first
// digit and stops with SECRET_TARGET_CHANGED, whose message ("the focus
// moved to another element") and hint (check the page and retry) send the
// agent into a loop that can never succeed. The boxes are siblings in the
// same form, document and frame. Nothing of the secret may leak in either
// case; this test records the outcome and checks the leak side always.
func TestReviewOTPBoxesSecretCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-otp.html", otpBoxesPage)
	const code = "908172"
	for _, tc := range reviewDrivers() {
		t.Run(tc.name, func(t *testing.T) {
			p := e.open(t, site+"/act/review-otp.html", func(o *Options) {
				o.Driver = tc.drv()
				secretTransform(code)(o)
			})
			r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			if strings.Contains(everything(r), code) || strings.Contains(everything(r), code[1:]) {
				t.Fatal("the result shows the code")
			}
			got := otpValues(t, p)
			code0 := action.Code("")
			if r.Error != nil {
				code0 = r.Error.Code
			}
			t.Logf("ok=%v code=%s boxes=%s", r.OK, code0, got)
			if !r.OK && code0 == vault.CodeTargetChanged && got != code[:1]+"_____" {
				t.Fatalf("stopped but boxes = %s; want only the first digit typed", got)
			}
		})
	}
}

// The same secret one-time code must end up in the boxes, as the plain
// code does: the boxes are one field to the person typing it.
func TestReviewOTPBoxesSecretCodeTyped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-otp.html", otpBoxesPage)
	p := e.open(t, site+"/act/review-otp.html", func(o *Options) {
		o.Driver = &input.Plain{}
		secretTransform("908172")(o)
	})
	r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
	if !r.OK || otpValues(t, p) != "908172" {
		t.Fatalf("a secret code into six boxes: ok=%v err=%+v boxes=%s", r.OK, r.Error, otpValues(t, p))
	}
}

// reRenderPage replaces the password input with a fresh node on every
// key, keeping its value and focus, as some controlled-input frameworks do.
const reRenderPage = `<div id="host"></div><output id="log">[]</output>
<script>
function mk(v){var i=document.createElement('input');i.type='password';i.id='pw';i.setAttribute('aria-label','Password');i.value=v;
i.addEventListener('input',function(){var n=mk(i.value);i.replaceWith(n);n.focus();n.setSelectionRange(n.value.length,n.value.length)});return i}
document.getElementById('host').appendChild(mk(''));
</script>`

// A field that is re-rendered on every key: the secret stops after the
// first character (the node it was authorised for is gone), with a clear
// error and nothing typed after it.
func TestReviewSecretIntoReRenderedField(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-rerender.html", reRenderPage)
	const secret = "Rr-secret-71"
	p := e.open(t, site+"/act/review-rerender.html", func(o *Options) {
		o.Driver = &input.Plain{}
		secretTransform(secret)(o)
	})
	r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
	if strings.Contains(everything(r), secret) {
		t.Fatal("the result shows the secret")
	}
	got := reviewValue(t, p, "pw")
	t.Logf("ok=%v err=%+v typed=%d", r.OK, r.Error, len(got))
	if !r.OK {
		mustFail(t, r, vault.CodeTargetChanged)
		if len(got) != 1 {
			t.Fatalf("after the stop the field holds %d characters; want 1", len(got))
		}
	}
}

const reviewPointPage = `<style>body{margin:0}#b{position:absolute;left:100px;top:120px;width:200px;height:60px}</style>
<button id="b">Target</button><output id="log">[]</output>
<script>
var ev=[];['mousedown','click'].forEach(function(t){addEventListener(t,function(e){ev.push({type:t,x:e.clientX,y:e.clientY,trusted:e.isTrusted});
document.getElementById('log').textContent=JSON.stringify(ev)},true)});
</script>`

// A point the agent chose (a click position, a raw mouse click) is pressed exactly, also with
// a humanized driver in careful mode; only the way there is humanized.
func TestReviewAgentPointsNotJittered(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-point.html", reviewPointPage)
	p := e.open(t, site+"/act/review-point.html", func(o *Options) {
		o.Driver = input.NewHuman(input.HumanOptions{Mode: input.ModeCareful, Seed: 5})
	})
	last := func() logEntry {
		l := pageLog(t, p, p.s, "")
		for i := len(l) - 1; i >= 0; i-- {
			if l[i]["type"] == "click" {
				return l[i]
			}
		}
		t.Fatal("no click")
		return nil
	}
	for i := 0; i < 3; i++ {
		mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Position: &input.Point{X: 7, Y: 9}, Common: Common{Observe: "none"}}))
		if c := last(); c["x"] != float64(107) || c["y"] != float64(129) || c["trusted"] != true {
			t.Fatalf("click at position (7,9) landed at %v,%v", c["x"], c["y"])
		}
		mustOK(t, p.Mouse(tctx(t), MouseOptions{Action: "click", X: 251, Y: 161, Common: Common{Observe: "none"}}))
		if c := last(); c["x"] != float64(251) || c["y"] != float64(161) {
			t.Fatalf("mouse click at (251,161) landed at %v,%v", c["x"], c["y"])
		}
	}
}

// After a secret code went into the boxes, no digit of it shows in a
// snapshot (each box is masked as holding part of a secret), nor in the
// result.
func TestReviewOTPBoxesSecretCodeMasked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/review-otp.html", otpBoxesPage)
	const code = "908172"
	p := e.open(t, site+"/act/review-otp.html", func(o *Options) {
		o.Driver = input.NewHuman(input.HumanOptions{Mode: input.ModeFast, Seed: 9})
		secretTransform(code)(o)
	})
	r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
	if !strings.Contains(everything(r), "value_split") {
		t.Errorf("no value_split notice: %s", everything(r))
	}
	snap := everything(mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Viewport: "all", MaxTokens: 100000})))
	if !strings.Contains(snap, "•") {
		t.Fatalf("the boxes are not shown masked:\n%s", snap)
	}
	for _, d := range code {
		if strings.Contains(snap, `"`+string(d)+`"`) || strings.Contains(snap, "value="+string(d)) || strings.Contains(snap, ": "+string(d)) {
			t.Fatalf("the snapshot shows the digit %c:\n%s", d, snap)
		}
	}
	if strings.Contains(everything(r), code[:2]) {
		t.Fatal("the result shows the code")
	}
}

// The focus may move on only to a code box of the same widget: a decoy box
// outside the group, or a large text field, stops the secret.
func TestReviewOTPBoxesSecretCodeLeavesGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// Six boxes; after the third the page sends the focus to a box of another form.
	serveHTML(e, "/act/review-otp-decoy.html", `<form id="f"><div><input id="c0" aria-label="Digit 1" maxlength="1">
<input id="c1" aria-label="Digit 2" maxlength="1"><input id="c2" aria-label="Digit 3" maxlength="1"><input id="c3" aria-label="Digit 4" maxlength="1">
<input id="c4" aria-label="Digit 5" maxlength="1"><input id="c5" aria-label="Digit 6" maxlength="1"></div></form>
<form id="g"><input id="d" aria-label="Other" maxlength="1"></form>
<script>var bs=[].slice.call(document.querySelectorAll('#f input')),d=document.getElementById('d');
bs.forEach(function(b,i){b.addEventListener('input',function(){(i===2?d:bs[i+1]).focus()})});</script>`)
	serveHTML(e, "/act/review-otp-big.html", `<form><input id="c0" aria-label="Digit 1" maxlength="1" inputmode="numeric">
<textarea id="big" aria-label="Notes"></textarea></form>
<script>var c0=document.getElementById('c0');c0.addEventListener('input',function(){document.getElementById('big').focus()});</script>`)
	for _, tc := range []struct{ url, other string }{
		{"/act/review-otp-decoy.html", "d"},
		{"/act/review-otp-big.html", "big"},
	} {
		t.Run(tc.other, func(t *testing.T) {
			p := e.open(t, site+tc.url, func(o *Options) {
				o.Driver = &input.Plain{}
				secretTransform("908172")(o)
			})
			r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#c0"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			mustFail(t, r, vault.CodeTargetChanged)
			if !strings.Contains(r.Error.Hint, "stop and tell the user") {
				t.Errorf("hint = %q", r.Error.Hint)
			}
			if v := reviewValue(t, p, tc.other); v != "" {
				t.Fatalf("the field outside the widget received %d characters", len(v))
			}
		})
	}
}
