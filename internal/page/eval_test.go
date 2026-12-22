package page

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// A result that cannot be sent back as JSON has its own code and a hint,
// never the raw protocol text.
func TestEvalUnserializableResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/form.html")
	for _, expr := range []string{"window", "(function(){var a={};a.self=a;return a})()"} {
		r := p.Eval(tctx(t), EvalOptions{Expression: expr})
		if r.OK {
			t.Logf("%s returned %v", expr, r.Data["value"])
			continue
		}
		if r.Error.Code != action.CodeEvalResult {
			t.Errorf("%s: %s %s", expr, r.Error.Code, r.Error.Message)
			continue
		}
		if r.Error.Hint == "" || strings.Contains(r.Error.Message, "Object reference chain") || strings.Contains(r.Error.Message, "by value") {
			t.Errorf("%s: raw or hintless error: %+v", expr, r.Error)
		}
	}
}

// An immediately invoked function returns its value whatever its body holds, and a statement
// list with a return of its own works too, with a target and without.
func TestEvalFormsInBrowser(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/form.html")
	for _, target := range []string{"", "#name"} {
		for _, expr := range []string{
			"(() => 5)()",
			"(() => {\n  return 5;\n})()",
			"(() => {\n  return 5;\n})();",
			"(function () {\n  return 5;\n})()",
			"(async () => {\n  return 5;\n})()",
			"return 5;",
			"function f() { return 5 }\nreturn f()",
			"if (true) { return 5 }",
		} {
			r := mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: expr, Locator: Locator{Target: target}}))
			if v, _ := r.Data["value"].(float64); v != 5 {
				t.Errorf("target %q: %q = %v", target, expr, r.Data["value"])
			}
		}
	}
	r := mustOK(t, p.Eval(tctx(t), EvalOptions{Locator: Locator{Target: "#name"},
		Expression: "(() => { const t = el.closest('form'); return JSON.stringify({id: el.id, ok: !!t}); })()"}))
	if s, _ := r.Data["value"].(string); !strings.Contains(s, `"id":"name"`) {
		t.Errorf("el in an invoked function: %v", r.Data["value"])
	}
	// Statements with no return of their own are an error, not a silent null.
	mustFail(t, p.Eval(tctx(t), EvalOptions{Expression: "const f = () => { return 1 }; f()", Locator: Locator{Target: "#name"}}), action.CodeEvalError)
}
