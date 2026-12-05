package page

import (
	"context"
	"fmt"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// TestPageSeesOnlyTrustedInput runs every kind of action against a page
// that records each DOM mutation and each untrusted event. The engine's
// scripts run in an isolated world and its input is trusted, so the page
// must record nothing, except where a scripted fallback is documented (a
// color input has no typing model: its value is set by script and the
// result says so).
func TestPageSeesOnlyTrustedInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/observed.html")
	ctx := tctx(t)
	// The parser's own work after the recorder started (the text after the
	// script) is the page's, not ours.
	resetSeen(t, p, ctx)
	txt := snap(t, p, SnapshotOptions{Mode: "full"})
	ref := func(name string) Locator { return Locator{Target: refFor(t, txt, name)} }
	checked := false
	steps := []struct {
		name string
		run  func() error
	}{
		{"snapshot", func() error { return errOf(p.Snapshot(ctx, SnapshotOptions{Mode: "full"})) }},
		{"click", func() error { return errOf(p.Click(ctx, ClickOptions{Locator: ref(`"Do it"`)})) }},
		{"double click", func() error { return errOf(p.Click(ctx, ClickOptions{Locator: ref(`"Do it"`), Count: 2})) }},
		{"right click", func() error { return errOf(p.Click(ctx, ClickOptions{Locator: ref(`"Do it"`), Button: "right"})) }},
		{"hover", func() error { return errOf(p.Hover(ctx, HoverOptions{Locator: ref(`"Name"`)})) }},
		{"focus", func() error { return errOf(p.Focus(ctx, FocusOptions{Locator: ref(`"Notes"`)})) }},
		{"fill", func() error { return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"Name"`), Text: "Ada Lovelace"})) }},
		{"fill again", func() error { return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"Name"`), Text: "Grace"})) }},
		{"fill append", func() error {
			return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"Name"`), Text: " Hopper", Append: true}))
		}},
		{"fill slowly", func() error {
			return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"Notes"`), Text: "line", Slowly: true}))
		}},
		{"type", func() error { return errOf(p.Type(ctx, TypeOptions{Locator: ref(`"Notes"`), Text: " más"})) }},
		{"press", func() error {
			return errOf(p.Press(ctx, PressOptions{Locator: ref(`"Notes"`), Keys: "End Shift+ArrowLeft Backspace"}))
		}},
		{"select", func() error {
			return errOf(p.Select(ctx, SelectOptions{Locator: ref(`"Plan"`), Values: []string{"Team"}}))
		}},
		{"select multiple", func() error {
			return errOf(p.Select(ctx, SelectOptions{Locator: ref(`"Extras"`), Values: []string{"Support", "Audit"}}))
		}},
		{"check", func() error { return errOf(p.Check(ctx, CheckOptions{Locator: ref(`"Accept terms"`)})) }},
		{"uncheck", func() error {
			return errOf(p.Check(ctx, CheckOptions{Locator: ref(`"Accept terms"`), Checked: &checked}))
		}},
		{"fill date", func() error { return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"Start"`), Text: "2026-05-06"})) }},
		{"fill time", func() error { return errOf(p.Fill(ctx, FillOptions{Locator: ref(`"At"`), Text: "14:30"})) }},
		{"drag", func() error { return errOf(p.Drag(ctx, DragOptions{From: ref(`"Card A"`), To: ref(`"Slot B"`)})) }},
		{"scroll", func() error { return errOf(p.Scroll(ctx, ScrollOptions{Direction: "down", Amount: 400})) }},
		{"scroll into view", func() error {
			return errOf(p.Scroll(ctx, ScrollOptions{Locator: ref(`"Far away"`), IntoView: true}))
		}},
		{"mouse wheel", func() error { return errOf(p.Mouse(ctx, MouseOptions{Action: "wheel", X: 50, Y: 50, DeltaY: -300})) }},
		{"wait text", func() error { return errOf(p.Wait(ctx, WaitOptions{Text: "Observed"})) }},
		{"wait stable", func() error { return errOf(p.Wait(ctx, WaitOptions{DOMStable: true})) }},
		{"wait state", func() error { return errOf(p.Wait(ctx, WaitOptions{Locator: ref(`"Do it"`), State: "enabled"})) }},
		{"eval", func() error { return errOf(p.Eval(ctx, EvalOptions{Expression: "document.title"})) }},
		{"eval on element", func() error {
			return errOf(p.Eval(ctx, EvalOptions{Locator: ref(`"Do it"`), Expression: "function(el){return el.textContent}"}))
		}},
	}
	for _, s := range steps {
		ctx = tctx(t) // each step has its own deadline; the steps' closures read ctx
		if err := s.run(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := seenByPage(t, p, ctx); len(got.Mutations) > 0 || len(got.Untrusted) > 0 {
			t.Fatalf("after %s the page saw mutations %v and untrusted events %v", s.name, got.Mutations, got.Untrusted)
		}
	}
	if got := seenByPage(t, p, ctx); got.Events == 0 {
		t.Fatal("the recorder saw no events at all")
	}
	// The documented fallback: a color input is set by script, and says so.
	r := mustOK(t, p.Fill(ctx, FillOptions{Locator: ref(`"Tint"`), Text: "#3366ff"}))
	if !hasNotice(r, "untrusted_events") {
		t.Errorf("color fill without the untrusted_events notice: %+v", r.Notices)
	}
	got := seenByPage(t, p, ctx)
	if len(got.Mutations) > 0 {
		t.Errorf("color fill mutated the DOM: %v", got.Mutations)
	}
	for _, u := range got.Untrusted {
		if u["target"] != "tint" {
			t.Errorf("untrusted %v on #%v", u["type"], u["target"])
		}
	}
}

type pageSeen struct {
	Mutations []map[string]any `json:"mutations"`
	Untrusted []map[string]any `json:"untrusted"`
	Events    int              `json:"events"`
}

func seenByPage(t *testing.T, p *Page, ctx context.Context) pageSeen {
	t.Helper()
	var s pageSeen
	gctx := cdp.WithGrant(ctx, cdp.GrantMainWorld, "test reads the page's recorder")
	if err := p.o.Worlds.CallMainWorld(gctx, p.s, "", `function(){return seen}`, nil, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func resetSeen(t *testing.T, p *Page, ctx context.Context) {
	t.Helper()
	gctx := cdp.WithGrant(ctx, cdp.GrantMainWorld, "test resets the page's recorder")
	if err := p.o.Worlds.CallMainWorld(gctx, p.s, "", `function(){seen.mutations=[];seen.untrusted=[];return true}`, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func errOf(r *action.Result) error {
	if r.OK {
		return nil
	}
	return fmt.Errorf("%s: %s", r.Error.Code, r.Error.Message)
}
