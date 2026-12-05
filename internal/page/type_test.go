package page

import (
	"context"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Type aimed at something that is not a text field sends nothing.
func TestTypeIntoNonField(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/keys.html")
	txt := snap(t, p, SnapshotOptions{})
	r := p.Type(tctx(t), TypeOptions{Locator: Locator{Target: refFor(t, txt, `"Button"`)}, Text: "abc", Common: Common{Observe: "none"}})
	err := mustFail(t, r, action.CodeNotEditable)
	if err.Hint == "" {
		t.Error("NOT_EDITABLE without a hint")
	}
	if l := pageLog(t, p, p.s, ""); len(l) != 0 {
		t.Fatalf("keys reached the page: %v", l)
	}
}

// Type into a field of a cross-site frame: the text lands there, and the
// text transform sees the frame's origin first.
func TestTypeIntoCrossSiteFrameField(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var origins []string
	p := e.open(t, site+"/snap/frames.html", func(o *Options) {
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			origins = f.Origins
			return []Segment{{Text: text}}, nil
		}
	})
	waitText(t, p, "Card number")
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Card number"`)
	mustOK(t, p.Type(tctx(t), TypeOptions{Locator: Locator{Target: ref}, Text: "4111 1111"}))
	if len(origins) < 2 || origins[0] != "https://idp.test" || origins[len(origins)-1] != "https://app.test" {
		t.Fatalf("origins = %v, want idp.test first and app.test last", origins)
	}
	h, err := p.resolve(tctx(t), mustSpec(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	if h.sess == p.s {
		t.Fatal("the card field is not in a cross-site frame session")
	}
	var v string
	if err := p.callOn(tctx(t), h.sess, h.obj, jsValue, nil, &v); err != nil {
		t.Fatal(err)
	}
	if v != "4111 1111" {
		t.Fatalf("field holds %q", v)
	}
}

// With NoActivate a background tab stays in the background: input fails
// with TAB_HIDDEN instead of switching tabs.
func TestNoActivateRefusesInputToHiddenTab(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/keys.html", func(o *Options) { o.NoActivate = true })
	var hidden bool
	evalIso(t, p, jsHidden, &hidden)
	if !hidden {
		t.Skip("the test tab is not in the background")
	}
	txt := snap(t, p, SnapshotOptions{})
	err := mustFail(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: refFor(t, txt, `"Button"`)}}), action.CodeTabHidden)
	if err.Hint == "" {
		t.Error("TAB_HIDDEN without a hint")
	}
	evalIso(t, p, jsHidden, &hidden)
	if !hidden {
		t.Error("the tab was brought to the front")
	}
}
