package page

import (
	"math"
	"testing"

	"github.com/reya-ai/reya-browser/internal/input"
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
