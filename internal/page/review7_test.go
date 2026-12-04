package page

import (
	"strings"
	"sync"
	"testing"
)

// review7: the origin an eval reports it ran in (EvalOptions.RanIn), which marks the site as
// scripted, and that reading it leaves nothing for a page to see.

// evalRanIn runs an eval and returns its result and the origin RanIn was given.
func evalRanIn(t *testing.T, p *Page, o EvalOptions) (string, string, bool) {
	t.Helper()
	var mu sync.Mutex
	ran, called := "", false
	o.RanIn = func(origin string) {
		mu.Lock()
		ran, called = origin, true
		mu.Unlock()
	}
	if o.Observe == "" {
		o.Observe = "none"
	}
	r := p.Eval(tctx(t), o)
	mu.Lock()
	defer mu.Unlock()
	if !called {
		t.Fatal("RanIn was not called")
	}
	return everything(r), ran, r.OK
}

// The origin is reported for every way of running a script, and nothing but the script's value
// reaches the result.
func TestReviewEvalRanInReportsOrigin(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/r7-eval.html", `<input id="name" value="v">`)
	p := e.open(t, site+"/act/r7-eval.html")
	for _, o := range []EvalOptions{
		{Expression: "1+1"},
		{Expression: "1+1", World: "main"},
		{Expression: "Promise.resolve(2)", World: "main"},
		{Expression: "el.id.length+(-2)", Locator: Locator{Target: "#name"}},
		{Expression: "return 4-2", Locator: Locator{Target: "#name"}, World: "main"},
	} {
		out, ran, ok := evalRanIn(t, p, o)
		if !ok || ran != site {
			t.Errorf("%+v: ok=%v ran=%q (%s)", o.Expression, ok, ran, out)
		}
		if !strings.Contains(out, `"value":2`) || strings.Count(out, `"o`) != strings.Count(out, `"ok"`) {
			t.Errorf("%s: result %s", o.Expression, out)
		}
	}
	// A script that throws, or never settles, reports no origin: every open site is then marked.
	for _, o := range []EvalOptions{
		{Expression: "throw new Error('x')", World: "main"},
		{Expression: "new Promise(function(){})", World: "main", Common: Common{TimeoutMS: 300}},
		{Expression: "new Promise(function(){})", Locator: Locator{Target: "#name"}, Common: Common{TimeoutMS: 300}},
	} {
		out, ran, ok := evalRanIn(t, p, o)
		if ok || ran != "" {
			t.Errorf("%s: ok=%v ran=%q (%s)", o.Expression, ok, ran, out)
		}
	}
}

// With a target, the agent's expression shares no scope with anything that reads the origin:
// assigning to o does not make the call report another origin.
func TestReviewEvalTargetScriptCannotSetOrigin(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/r7-eval-o.html", `<input id="name" value="v">`)
	p := e.open(t, site+"/act/r7-eval-o.html")
	for _, o := range []EvalOptions{
		{Expression: `(o="https://elsewhere.test", el.id)`, Locator: Locator{Target: "#name"}},
		{Expression: `o="https://elsewhere.test"; return el.id`, Locator: Locator{Target: "#name"}},
		{Expression: `(o="https://elsewhere.test", el.id)`, Locator: Locator{Target: "#name"}, World: "main"},
	} {
		_, ran, _ := evalRanIn(t, p, o)
		if ran != site && ran != "" {
			t.Errorf("%s (world %q): the call reported it ran in %q", o.Expression, o.World, ran)
		}
	}
}

// A page's own world, before any script of the agent: a page that hooks Promise.prototype.then
// or instanceof Promise learns nothing of a main-world eval of "1+1".
func TestReviewEvalMainUnobservable(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/r7-hook.html", `<p id="seen"></p><script>
var seen=document.getElementById('seen'),then=Promise.prototype.then;
Object.defineProperty(Promise.prototype,'then',{configurable:true,get:function(){seen.textContent+='then;';return then}});
Object.defineProperty(Promise,Symbol.hasInstance,{configurable:true,value:function(v){seen.textContent+='instanceof:'+v+';';return Function.prototype[Symbol.hasInstance].call(this,v)}});
</script>`)
	p := e.open(t, site+"/act/r7-hook.html")
	mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: "1+1", World: "main", Common: Common{Observe: "none"}}))
	r := mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: "document.getElementById('seen').textContent", Common: Common{Observe: "none"}}))
	if got := everything(r); !strings.Contains(got, `"value":""`) {
		t.Errorf("the page saw the eval: %s", got)
	}
}

// A page that has replaced Promise (an old polyfill, or a page that removes it): a main-world eval
// of a plain expression still runs and returns its value.
func TestReviewEvalMainWithPagePromiseReplaced(t *testing.T) {
	e := newEnv(t)
	for name, script := range map[string]string{
		"undefined":    `window.Promise=undefined;`,
		"plain object": `window.Promise={prototype:{}};`,
	} {
		t.Run(name, func(t *testing.T) {
			path := "/act/r7-promise-" + strings.ReplaceAll(name, " ", "-") + ".html"
			serveHTML(e, path, `<p>x</p><script>`+script+`</script>`)
			p := e.open(t, site+path)
			out, ran, ok := evalRanIn(t, p, EvalOptions{Expression: "1+1", World: "main"})
			if !ok || !strings.Contains(out, `"value":2`) {
				t.Errorf("ok=%v ran=%q: %s", ok, ran, out)
			}
		})
	}
}

// review7Secret is a password typed in the fill tests below (12 characters, not a code).
const review7Secret = "Wq8-Tz3!Lp6#"

// Fields that change under a secret's single insert: one shorter than the secret (the rest is not
// typed anywhere else even when the page moves the focus on), one that replaces itself with a
// plain text box on the first input event, and a contenteditable. Nothing of 4 characters or more
// of the secret shows in a snapshot, and nothing reaches a second field.
func TestReviewSecretSingleInsertRestructuringFields(t *testing.T) {
	e := newEnv(t)
	cases := []struct{ name, body, target string }{
		{"maxlength shorter", `<form><input id="a" maxlength="6" aria-label="Part one"><input id="b" aria-label="Part two"></form>
<script>var a=document.getElementById('a');a.addEventListener('input',function(){if(a.value.length>=6)document.getElementById('b').focus()})</script>`, "#a"},
		{"replaces itself", `<form id="f"><input id="a" type="password" aria-label="Password"><input id="b" aria-label="Other"></form>
<script>var a=document.getElementById('a');a.addEventListener('input',function(){var n=document.createElement('input');n.id='c';
n.setAttribute('aria-label','Shown');n.value=a.value;a.replaceWith(n);document.getElementById('b').focus()},{once:true})</script>`, "#a"},
		{"contenteditable", `<div id="a" contenteditable="true" role="textbox" aria-label="Notes"></div><input id="b" aria-label="Other">
<p id="echo"></p><script>var a=document.getElementById('a');a.addEventListener('input',function(){document.getElementById('echo').textContent='typed '+a.textContent})</script>`, "#a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := "/act/r7-" + strings.ReplaceAll(c.name, " ", "-") + ".html"
			serveHTML(e, path, c.body)
			p := e.open(t, site+path, func(o *Options) { secretTransform(review7Secret)(o) })
			r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: c.target}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			if v := reviewValue(t, p, "b"); v != "" {
				t.Errorf("the second field holds %d characters (fill ok=%v)", len(v), r.OK)
			}
			out := snapshotAll(t, p) + everything(r)
			if got := pieces(out, review7Secret, 4); len(got) > 0 {
				t.Errorf("the output shows %q (fill ok=%v): %s", got[0], r.OK, out)
			}
		})
	}
}
