package page

import (
	"context"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/input"
)

const swapSecret = "Swap-Secret-55210"

// swapPage moves the focus to a decoy field once the password field holds
// three characters, and logs both fields' lengths.
const swapPage = `<label>Password <input id="pw" type="password"></label> <label>Decoy <input id="decoy"></label>
<output id="log">[]</output>
<script>
var pw=document.getElementById('pw'),decoy=document.getElementById('decoy');
function log(){document.getElementById('log').textContent=JSON.stringify([{type:'len',pw:pw.value.length,decoy:decoy.value.length}])}
pw.addEventListener('input',function(){if(pw.value.length===3)decoy.focus();log()});
decoy.addEventListener('input',log);
</script>`

// A secret goes into its field whole, in one input event, with a plain
// driver and a humanized one alike: a page that moves the focus once the
// field holds a few characters never sees it part-way, and nothing reaches
// the decoy. (Code boxes, the one place a secret goes character by
// character, are re-checked before every character: see the code-box tests.)
func TestSecretGoesInWholeBeforePageMovesFocus(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/swap.html", swapPage)
	for _, tc := range []struct {
		name string
		drv  func() input.Driver
	}{
		{"plain", func() input.Driver { return &input.Plain{} }},
		{"fast", func() input.Driver { return input.NewHuman(input.HumanOptions{Mode: input.ModeFast, Seed: 7}) }},
		{"off", func() input.Driver { return input.NewHuman(input.HumanOptions{Mode: input.ModeOff, Seed: 7}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := e.open(t, site+"/act/swap.html", func(o *Options) {
				o.Driver = tc.drv()
				o.TextTransform = func(context.Context, FieldContext, string) ([]Segment, error) {
					return []Segment{{Text: swapSecret, Secret: true, Name: "pw"}}, nil
				}
			})
			r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
			if strings.Contains(everything(r), swapSecret) {
				t.Fatal("the result shows the secret")
			}
			l := findLog(pageLog(t, p, p.s, ""), "len", "")
			if l == nil || l["pw"] != float64(len(swapSecret)) || l["decoy"] != float64(0) {
				t.Fatalf("after the fill: %v; want the whole secret in the field at its first input and none in the decoy", l)
			}
		})
	}
}

// keyLog records trusted key and pointer events and the order of the click's
// events.
const keyLogPage = `<textarea id="ta" aria-label="Notes"></textarea><input id="code" aria-label="Code" maxlength="6" inputmode="numeric">
<button id="b">Go</button><output id="log">[]</output>
<script>
var st={moves:0,keys:0,inserts:0,untrusted:0,order:[]};
function log(){document.getElementById('log').textContent=JSON.stringify([Object.assign({type:'stats'},st)])}
addEventListener('mousemove',function(e){if(e.isTrusted)st.moves++;else st.untrusted++;log()},true);
addEventListener('keydown',function(e){if(e.isTrusted)st.keys++;else st.untrusted++;log()},true);
addEventListener('beforeinput',function(e){if(e.inputType==='insertText'&&!e.isTrusted)st.untrusted++;log()},true);
['mousedown','mouseup','click'].forEach(function(t){addEventListener(t,function(e){if(e.target.id==='b'){st.order.push(t+(e.isTrusted?'':'!'))}log()},true)});
</script>`

// A humanized click travels to the element (several trusted moves) and
// presses it; humanized fills type key by key.
func TestHumanizedClickAndFill(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/human.html", keyLogPage)
	p := e.open(t, site+"/act/human.html", func(o *Options) {
		o.Driver = input.NewHuman(input.HumanOptions{Mode: input.ModeFast, Seed: 11})
	})
	mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}))
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#ta"}, Text: "hello there", Common: Common{Observe: "none"}}))
	// Careful mode on a field with an input mode and a length limit: no typos, the value is exact.
	mustOK(t, p.Fill(WithInputMode(tctx(t), input.ModeCareful), FillOptions{Locator: Locator{Target: "#code"}, Text: "123456", Common: Common{Observe: "none"}}))
	st := findLog(pageLog(t, p, p.s, ""), "stats", "")
	if st == nil {
		t.Fatal("no stats")
	}
	if st["moves"].(float64) < 3 || st["untrusted"].(float64) != 0 {
		t.Errorf("stats = %v; want a trail of trusted moves and nothing untrusted", st)
	}
	order, _ := st["order"].([]any)
	if len(order) < 3 || order[0] != "mousedown" || order[1] != "mouseup" || order[2] != "click" {
		t.Errorf("click events = %v", order)
	}
	if st["keys"].(float64) < float64(len("hello there")+len("123456")) {
		t.Errorf("keys = %v; the fills were not typed key by key", st["keys"])
	}
	var v struct{ TA, Code string }
	if err := p.o.Worlds.CallValue(tctx(t), p.s, "", `function(){return {TA:document.getElementById('ta').value,Code:document.getElementById('code').value}}`, nil, &v); err != nil {
		t.Fatal(err)
	}
	if v.TA != "hello there" || v.Code != "123456" {
		t.Errorf("values = %+v", v)
	}
}

// Free text only takes typos in careful mode, and never a field with
// limits.
func TestFreeTextFields(t *testing.T) {
	for _, tc := range []struct {
		f    field
		want bool
	}{
		{field{Kind: "text", Type: "text"}, true},
		{field{Kind: "text"}, true},
		{field{Kind: "textarea"}, true},
		{field{Kind: "contenteditable"}, true},
		{field{Kind: "text", Type: "search"}, true},
		{field{Kind: "text", Type: "email"}, false},
		{field{Kind: "text", Type: "password"}, false},
		{field{Kind: "text", Type: "number"}, false},
		{field{Kind: "text", MaxLength: 10}, false},
		{field{Kind: "text", OTP: true}, false},
		{field{Kind: "text", Restricted: true}, false},
		{field{Kind: "select"}, false},
	} {
		if got := tc.f.freeText(); got != tc.want {
			t.Errorf("%+v: freeText = %v", tc.f, got)
		}
	}
}

// The input mode of a call: its own, else the driver's; a plain driver is
// always off.
func TestInputModeOfCall(t *testing.T) {
	plain := &Page{o: Options{Driver: &input.Plain{}}}
	if m := plain.inputMode(WithInputMode(context.Background(), input.ModeCareful)); m != input.ModeOff {
		t.Errorf("plain driver mode = %s", m)
	}
	h := &Page{o: Options{Driver: input.NewHuman(input.HumanOptions{Mode: input.ModeFast})}}
	if m := h.inputMode(context.Background()); m != input.ModeFast {
		t.Errorf("driver mode = %s", m)
	}
	ctx := WithInputMode(context.Background(), input.ModeCareful)
	if m := h.inputMode(ctx); m != input.ModeCareful {
		t.Errorf("call mode = %s", m)
	}
	if m := h.inputMode(h.atMostFast(ctx)); m != input.ModeFast {
		t.Errorf("capped mode = %s", m)
	}
	if h.budget(ctx).Click(1, 0) <= h.budget(WithInputMode(context.Background(), input.ModeOff)).Click(1, 0) {
		t.Error("careful clicks have no budget beyond off")
	}
	if !input.CallOptionsFrom(exact(ctx)).Exact || input.CallOptionsFrom(exact(ctx)).Mode != input.ModeCareful {
		t.Error("exact lost the call's mode")
	}
}
