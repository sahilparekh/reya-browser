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
