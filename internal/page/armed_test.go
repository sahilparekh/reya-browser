package page

import (
	"context"
	"errors"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/input"
)

// SecretArmed is called once the field's document is recorded as holding the secret and before
// the first character of it: its error stops the fill (fill and act type alike) with nothing
// typed.
func TestSecretArmedBeforeFirstCharacter(t *testing.T) {
	e := newEnv(t)
	serveHTML(e, "/act/armed.html", `<form><input id="pw" type="password" aria-label="Password"></form>`)
	refuse := errors.New("marked meanwhile")
	for _, tool := range []string{"fill", "type"} {
		t.Run(tool, func(t *testing.T) {
			var p *Page
			calls, held := 0, false
			p = e.open(t, site+"/act/armed.html", func(o *Options) {
				o.Driver = &input.Plain{}
				secretTransform("Armed-Secret-31")(o)
				o.SecretArmed = func(ctx context.Context, f FieldContext) error {
					calls++
					held = p.HoldsSecret(ctx) && f.Tool == tool
					return refuse
				}
			})
			var res = p.Type(tctx(t), TypeOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			if tool == "fill" {
				res = p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}})
			}
			if res.OK || calls == 0 || !held {
				t.Fatalf("ok=%v calls=%d held=%v", res.OK, calls, held)
			}
			if v := reviewValue(t, p, "pw"); v != "" {
				t.Fatalf("the field holds %d characters", len(v))
			}
		})
	}
}
