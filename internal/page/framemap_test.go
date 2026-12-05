package page

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
)

func TestFrameMapRoundTrip(t *testing.T) {
	// A 200x100 frame viewport scaled by 0.5 and rotated 90 degrees,
	// placed at (300, 50).
	m := frameMap{o: input.Point{X: 300, Y: 50}, a: input.Point{X: 0, Y: 100}, b: input.Point{X: -50, Y: 0}, w: 200, h: 100}
	got := m.out(input.Point{X: 200, Y: 100})
	if math.Abs(got.X-250) > 1e-9 || math.Abs(got.Y-150) > 1e-9 {
		t.Fatalf("out = %+v, want (250, 150)", got)
	}
	for _, pt := range []input.Point{{X: 0, Y: 0}, {X: 37, Y: 81}, {X: 200, Y: 100}} {
		back, ok := m.in(m.out(pt))
		if !ok || math.Abs(back.X-pt.X) > 1e-9 || math.Abs(back.Y-pt.Y) > 1e-9 {
			t.Fatalf("in(out(%+v)) = %+v, %v", pt, back, ok)
		}
	}
	if _, ok := (frameMap{w: 1, h: 1}).in(input.Point{}); ok {
		t.Fatal("a flat frame inverted")
	}
}

func TestClickInRotatedCrossSiteFrame(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/frame-rotated.html")
	clickLogTarget(t, p, `"Pay now"`, "pay")
}

func TestClickInNestedFrameOfRotatedFrame(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/frame-rotated.html")
	clickLogTarget(t, p, `"Verify me"`, "verify")
}

func TestClickInZoomedCrossSiteFrame(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/frame-zoom.html")
	clickLogTarget(t, p, `"Pay now"`, "pay")
}

func TestClickInCrossSiteFrameInsideScaledSameSiteFrame(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/frame-nested.html")
	clickLogTarget(t, p, `"Pay now"`, "pay")
}

// shownLate is a driver that, before its first input, hides the tab
// behind another one and lets the page bring it back, as it does before
// any input to a hidden tab, then sends the input at once: it stands for a
// tab that went to the background between the action's checks and its
// input, on a machine where the frames redraw late.
type shownLate struct {
	input.Driver
	armed *atomic.Bool
	flip  func(ctx context.Context)
}

func (d shownLate) Move(ctx context.Context, s *cdp.Session, to input.Point, mods input.Mods) error {
	if d.armed.CompareAndSwap(true, false) {
		d.flip(ctx)
	}
	return d.Driver.Move(ctx, s, to, mods)
}

func (d shownLate) Click(ctx context.Context, s *cdp.Session, t input.Target, o input.ClickOpts) error {
	if d.armed.CompareAndSwap(true, false) {
		d.flip(ctx)
	}
	return d.Driver.Click(ctx, s, t, o)
}

// A click in a cross-site frame right after its tab came back to the front
// reaches the frame. Until the frames redraw, the browser routes input at
// the frame's position by what was drawn before (or to the frame's owner
// in the parent page), while every DOM hit test already passes; the click
// must wait for the frame to take the pointer, not report a click that
// landed nowhere.
func TestClickInCrossSiteFrameAfterTabShown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	other := e.open(t, "")
	var p *Page
	armed := new(atomic.Bool)
	flip := func(ctx context.Context) {
		if _, err := cdproto.Call(ctx, other.s, cdppage.BringToFront, cdproto.Empty{}); err != nil {
			t.Error(err)
			return
		}
		deadline := time.Now().Add(scaled(5 * time.Second))
		for time.Now().Before(deadline) {
			var hidden bool
			if p.o.Worlds.CallValue(ctx, p.s, "", jsHidden, nil, &hidden) == nil && hidden {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := p.front(ctx); err != nil {
			t.Error(err)
		}
	}
	p = e.open(t, site+"/act/frame-rotated.html", func(o *Options) {
		o.Driver = shownLate{Driver: &input.Plain{}, armed: armed, flip: flip}
	})
	waitText(t, p, "Pay now")
	ref := refFor(t, snap(t, p, SnapshotOptions{}), `"Pay now"`)
	for i := 1; i <= 4; i++ {
		armed.Store(true)
		mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}, Common: Common{TimeoutMS: scaledMS(5000), Observe: "none"}}))
		h, err := p.resolve(tctx(t), mustSpec(t, ref))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, l := range pageLog(t, p, h.sess, "") {
			if l["type"] == "click" && l["target"] == "pay" {
				n++
			}
		}
		if n != i {
			t.Fatalf("click %d: the frame saw %d clicks", i, n)
		}
	}
}
