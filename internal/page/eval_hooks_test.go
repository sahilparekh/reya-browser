package page

import (
	"strings"
	"testing"
)

// A page that hooks what a wrapper around the agent's script would touch (Promise.prototype.then,
// Symbol.hasInstance on Promise, Function.prototype.call, apply and toString) observes nothing
// of an eval of "1+1", in either world, with a target or without one; and the eval still
// returns its value.
func TestEvalUnobservedByPageHooks(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/eval-hooks.html", `<input id="x" value="v"><p id="seen"></p><script>
var seen=document.getElementById('seen');function note(w){seen.textContent+=w+';'}
var then=Promise.prototype.then;
Object.defineProperty(Promise.prototype,'then',{configurable:true,get:function(){note('then');return then}});
Object.defineProperty(Promise,Symbol.hasInstance,{configurable:true,value:function(v){note('instanceof');return Function.prototype[Symbol.hasInstance].call(this,v)}});
['call','apply','toString'].forEach(function(k){var f=Function.prototype[k];Object.defineProperty(Function.prototype,k,{configurable:true,writable:true,
value:function(){note(k);return f.apply?Reflect.apply(f,this,arguments):undefined}})});
</script>`)
	p := e.open(t, site+"/act/eval-hooks.html")
	for _, o := range []EvalOptions{
		{Expression: "1+1", World: "main"},
		{Expression: "1+1"},
		{Expression: "1+1", World: "main", Locator: Locator{Target: "#x"}},
		{Expression: "1+1", Locator: Locator{Target: "#x"}},
	} {
		o.Observe = "none"
		r := mustOK(t, p.Eval(tctx(t), o))
		if !strings.Contains(everything(r), `"value":2`) {
			t.Errorf("%+v: %s", o, everything(r))
		}
		seen := mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: "document.getElementById('seen').textContent", Common: Common{Observe: "none"}}))
		if !strings.Contains(everything(seen), `"value":""`) {
			t.Fatalf("world %q, target %q: the page saw the eval: %s", o.World, o.Target, everything(seen))
		}
	}
}
