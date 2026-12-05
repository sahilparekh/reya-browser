package tabs_test

import (
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// TestChromeHeadlessSessionTabNotCovered: a headless session's tab is never hidden by another
// window of its browser. Headless Chrome places a new window over the last one, offset only where
// the screen leaves room; with a window that fills the available area both get the same bounds,
// and the new window's tab then reads "hidden" for good (activation does not help). Every window
// is given the same bounds here, as that placement does: the session's tab must stay shown.
func TestChromeHeadlessSessionTabNotCovered(t *testing.T) {
	env := startBrowser(t, nil, func(o *tabs.Options) { o.Headless = true; o.OwnWindow = true })
	ctx := env.ctx(20 * time.Second)
	b := env.b.Conn().Browser()
	ts, err := cdproto.Call(ctx, b, target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		t.Fatal(err)
	}
	wins := map[browser.WindowID]bool{}
	for _, ti := range ts.TargetInfos {
		if ti.Type != "page" {
			continue
		}
		w, err := cdproto.Call(ctx, b, browser.GetWindowForTarget, browser.GetWindowForTargetParams{TargetID: ti.TargetID})
		if err != nil {
			t.Fatal(err)
		}
		wins[w.WindowID] = true
	}
	left, top := int64(0), int64(0)
	for id := range wins {
		bounds := &browser.Bounds{Left: &left, Top: &top, Width: 1200, Height: 800}
		if _, err := cdproto.Call(ctx, b, browser.SetWindowBounds, browser.SetWindowBoundsParams{WindowID: id, Bounds: bounds}); err != nil {
			t.Fatal(err)
		}
	}
	if len(wins) != 1 {
		t.Errorf("the browser has %d windows; the session's tabs belong in the one it has", len(wins))
	}
	tg, err := env.tr.Target(env.tr.ActiveTab())
	if err != nil {
		t.Fatal(err)
	}
	// The browser works out what covers what asynchronously: give it time, then look.
	time.Sleep(2 * time.Second)
	var state string
	if err := env.reg.CallValue(ctx, tg.Session(), "", `function(){return document.visibilityState}`, nil, &state); err != nil {
		t.Fatal(err)
	}
	if state != "visible" {
		t.Fatalf("the session's tab reads %q with every window at the same bounds", state)
	}
}
