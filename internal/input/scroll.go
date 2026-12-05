package input

import (
	"context"
	"math"
	"time"

	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// wheelStep is one mouseWheel event of a planned gesture.
type wheelStep struct {
	T      time.Duration
	DX, DY float64
}

// Wheel models. A notched wheel (Linux, Windows) turns in whole notches of
// one fixed size; a macOS trackpad reports small whole-pixel deltas at the
// display rate that swell and then decay as the momentum runs out.
const (
	notchPx      = 100.0
	notchGapMin  = 16 * ms
	notchGapMax  = 60 * ms
	trackpadRate = 16667 * time.Microsecond
)

// WheelDistance returns how far a Wheel call asked for dx, dy actually
// scrolls in the mode of ctx. Distances are whole pixels. A notched wheel
// (any platform but macOS) only turns whole notches of 100 px: the
// distance on each axis is rounded to the nearest notch (at least one for
// any distance of a pixel or more) and capped per call (60 notches in
// fast mode, 90 in careful), so a long scroll takes several calls. Off
// mode scrolls exactly dx, dy. Callers that report a scroll should measure
// what moved, as with any wheel.
func (h *Human) WheelDistance(ctx context.Context, dx, dy float64) (float64, float64) {
	_, p := h.call(ctx)
	return wheelDistance(p, h.o.Platform.Mac(), dx, dy)
}

func wheelDistance(p profile, mac bool, dx, dy float64) (float64, float64) {
	switch {
	case p.mode == ModeOff || math.Hypot(dx, dy) < 1:
		return dx, dy
	case mac:
		return math.Round(dx), math.Round(dy)
	}
	return notches(p, dx) * notchPx, notches(p, dy) * notchPx
}

// notches is the signed number of notches a notched wheel turns for d.
func notches(p profile, d float64) float64 {
	a := math.Abs(d)
	if a < 1 {
		return 0
	}
	n := math.Min(math.Max(1, math.Round(a/notchPx)), float64(p.wheelEventsMax))
	return math.Copysign(n, d)
}

// planWheel plans a wheel scroll of dx, dy (see WheelDistance for what is
// scrolled) as a gesture of several events, sometimes overshooting a
// little and scrolling back. mac picks the trackpad model. Deltas are
// whole pixels.
func planWheel(r *RNG, p profile, mac bool, dx, dy float64) []wheelStep {
	if p.mode == ModeOff || math.Hypot(dx, dy) < 1 {
		return []wheelStep{{0, dx, dy}}
	}
	if mac {
		return planTrackpad(r, p, math.Round(dx), math.Round(dy))
	}
	// A wheel turns one axis: vertical notches, then (rarely both) the
	// horizontal ones, as a tilt or Shift+wheel would send them.
	ny, nx := notches(p, dy), notches(p, dx)
	limit := p.scrollMax
	if nx != 0 && ny != 0 {
		limit = limit * 6 / 10
	}
	var out []wheelStep
	var t time.Duration
	for _, axis := range []struct {
		n        float64
		vertical bool
	}{{ny, true}, {nx, false}} {
		if axis.n == 0 {
			continue
		}
		if len(out) > 0 {
			t = out[len(out)-1].T + time.Duration(r.Tri(float64(80*ms), float64(200*ms)))
		}
		n := int(math.Abs(axis.n))
		sign := math.Copysign(1, axis.n)
		over := n >= 2 && r.Bool(p.scrollOvershootP)
		count := n
		if over {
			count++ // one notch too far, then one back
		}
		for _, g := range notchTimes(r, p, count, limit) {
			out = append(out, notchStep(t+g, sign*notchPx, axis.vertical))
		}
		if over {
			back := out[len(out)-1].T + time.Duration(r.Tri(float64(150*ms), float64(350*ms)))
			out = append(out, notchStep(back, -sign*notchPx, axis.vertical))
		}
	}
	return out
}

func notchStep(t time.Duration, d float64, vertical bool) wheelStep {
	if vertical {
		return wheelStep{T: t, DY: d}
	}
	return wheelStep{T: t, DX: d}
}

// notchTimes returns the times of n notches of one flick, from 0, lasting
// at most limit: notches come quickly after the first few and slow down as
// the wheel stops.
func notchTimes(r *RNG, p profile, n int, limit time.Duration) []time.Duration {
	gaps := make([]time.Duration, n)
	var total time.Duration
	for i := 1; i < n; i++ {
		x := float64(i) / float64(n)
		var shape float64
		if x < 0.3 {
			shape = 0.5 * math.Pow((0.3-x)/0.3, 2)
		} else {
			shape = math.Pow((x-0.3)/0.7, 2)
		}
		g := float64(notchGapMin) + float64(notchGapMax-notchGapMin)*shape
		gaps[i] = time.Duration(g * r.Uniform(0.8, 1.2))
		total += gaps[i]
	}
	k := 1.0
	if total > limit {
		k = float64(limit) / float64(total)
	}
	ts := make([]time.Duration, n)
	for i := 1; i < n; i++ {
		ts[i] = ts[i-1] + max(time.Duration(float64(gaps[i])*k), p.frameMin)
	}
	return ts
}

// planTrackpad plans a trackpad flick of whole-pixel dx, dy: deltas along
// the direction of travel, each axis rounded to whole pixels with the
// remainder carried so each axis adds up exactly.
func planTrackpad(r *RNG, p profile, dx, dy float64) []wheelStep {
	m := math.Hypot(dx, dy)
	if m < 1 {
		return []wheelStep{{0, dx, dy}}
	}
	main, extra := 1.0, 0.0
	if m >= 200 && r.Bool(p.scrollOvershootP) {
		extra = r.Uniform(0.03, 0.08)
		main += extra
	}
	var out []wheelStep
	emit := func(t0 time.Duration, ts []time.Duration, ws []float64, fx, fy float64) {
		var sum float64
		for _, w := range ws {
			sum += w
		}
		var cx, cy, px, py float64
		for i, w := range ws {
			cx += fx * w / sum
			cy += fy * w / sum
			nx, ny := math.Round(cx), math.Round(cy)
			if i == len(ws)-1 {
				nx, ny = fx, fy
			}
			if nx != px || ny != py {
				out = append(out, wheelStep{t0 + ts[i], nx - px, ny - py})
			}
			px, py = nx, ny
		}
	}
	// Main flick, overshooting by extra; then back by the overshoot.
	ox, oy := math.Round(dx*extra), math.Round(dy*extra)
	ts, ws := flick(r, p, m*main, p.scrollMax)
	emit(0, ts, ws, dx+ox, dy+oy)
	if ox != 0 || oy != 0 {
		t0 := out[len(out)-1].T + time.Duration(r.Tri(float64(150*ms), float64(350*ms)))
		bt, bw := flick(r, p, math.Hypot(ox, oy), p.scrollMax/3)
		emit(t0, bt, bw, -ox, -oy)
	}
	return out
}

// flick returns the event times and relative delta weights of one
// trackpad flick of about amount pixels lasting at most limit.
func flick(r *RNG, p profile, amount float64, limit time.Duration) ([]time.Duration, []float64) {
	n := int(math.Round(amount / r.Uniform(14, 22)))
	n = max(6, min(n, int(limit/trackpadRate)))
	ramp := max(1, min(4, n/4))
	rho := math.Pow(0.04, 1/float64(max(1, n-ramp-1)))
	ts := make([]time.Duration, n)
	ws := make([]float64, n)
	for i := range n {
		if i < ramp {
			ws[i] = float64(i+1) / float64(ramp+1) * r.Uniform(0.85, 1.15)
		} else {
			ws[i] = math.Pow(rho, float64(i-ramp)) * r.Uniform(0.9, 1.1)
		}
		if i > 0 {
			ts[i] = ts[i-1] + max(time.Duration(float64(trackpadRate)*r.Uniform(0.92, 1.08)), p.frameMin)
		}
	}
	return ts, ws
}

// Wheel implements Driver: the pointer travels to at if it is elsewhere
// and the wheel turns there in a gesture of several events. See
// WheelDistance for how far it scrolls.
func (h *Human) Wheel(ctx context.Context, s *cdp.Session, at Point, dx, dy float64) error {
	_, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Wheel(ctx, s, at, dx, dy)
	}
	tb := h.tab(ctx, s)
	if h.base.state(s).at != at {
		if err := h.moveTo(ctx, s, tb, p, at, 100, 0); err != nil {
			return err
		}
	}
	var plan []wheelStep
	var pause time.Duration
	tb.draw(func(r *RNG) {
		pause = time.Duration(r.Tri(float64(p.dwellMin)/2, float64(p.dwellMax)/2))
		plan = planWheel(r, p, h.o.Platform.Mac(), dx, dy)
	})
	_, lastMove, _ := tb.times()
	if err := h.waitSince(ctx, lastMove, pause); err != nil {
		return err
	}
	if err := h.settle(ctx, tb, p); err != nil {
		return err
	}
	cur := h.base.state(s).at
	run := h.newRunner(ctx, plan[len(plan)-1].T)
	for _, st := range plan {
		if err := run.at(st.T); err != nil {
			return err
		}
		// Chrome needs both deltas on a wheel event, and the generated
		// params leave zero values out.
		if err := s.Call(ctx, cdpinput.DispatchMouseEvent.Method, wheelParams{
			Type: cdpinput.DispatchMouseEventTypeMouseWheel, X: cur.X, Y: cur.Y, DeltaX: st.DX, DeltaY: st.DY,
		}, nil); err != nil {
			return err
		}
		now := h.clock().Now()
		tb.mark(func(tb *tab) { tb.lastInput = now })
	}
	return nil
}
