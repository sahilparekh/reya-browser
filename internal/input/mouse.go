package input

import (
	"context"
	"errors"
	"math"
	"time"

	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// pathPoint is one mouseMoved event of a planned move: where, and when
// (offset from the start of the plan).
type pathPoint struct {
	P Point
	T time.Duration
}

// movePlan is a planned pointer move. Dur is when the last point is sent.
type movePlan struct {
	Pts       []pathPoint
	Dur       time.Duration
	Overshoot bool
}

// rect bounds pointer paths (the viewport). An unknown edge is +Inf.
type rect struct{ minX, minY, maxX, maxY float64 }

func (b rect) clamp(p Point) Point {
	return Point{math.Max(b.minX, math.Min(b.maxX, p.X)), math.Max(b.minY, math.Min(b.maxY, p.Y))}
}

// include grows b to hold p (a target outside a stale viewport).
func (b rect) include(p Point) rect {
	b.minX, b.minY = math.Min(b.minX, p.X), math.Min(b.minY, p.Y)
	b.maxX, b.maxY = math.Max(b.maxX, p.X), math.Max(b.maxY, p.Y)
	return b
}

func dist(a, b Point) float64 { return math.Hypot(b.X-a.X, b.Y-a.Y) }

// fitts is the movement time of Fitts's law for distance d to a target of
// width w.
func fitts(p profile, d, w float64) time.Duration {
	return p.fittsA + time.Duration(float64(p.fittsB)*math.Log2(d/w+1))
}

// minJerk is the position (0..1) at time tau (0..1) of the smoothest
// point-to-point reach: velocity rises and falls in a bell. Warping tau
// moves the velocity peak a little earlier, as in the ballistic first part
// of a real reach.
func minJerk(tau float64) float64 {
	tau = math.Pow(tau, 0.85)
	return tau * tau * tau * (10 - 15*tau + 6*tau*tau)
}

func bezier(p0, p1, p2, p3 Point, t float64) Point {
	u := 1 - t
	a, b, c, d := u*u*u, 3*u*u*t, 3*u*t*t, t*t*t
	return Point{a*p0.X + b*p1.X + c*p2.X + d*p3.X, a*p0.Y + b*p1.Y + c*p2.Y + d*p3.Y}
}

// maxBend is the largest sideways offset of a path's control points, so a
// long move arcs like a wrist turn rather than a wide loop.
const maxBend = 160.0

// planMove plans a move from from to to, a target of width w, inside b.
// The last point is exactly to; points are whole pixels otherwise, spaced
// at the mouse's report rate; the whole move fits the mode's move cap.
func planMove(r *RNG, p profile, from, to Point, w float64, b rect) movePlan {
	d := dist(from, to)
	if d < 0.5 {
		return movePlan{}
	}
	if p.mode == ModeOff {
		return movePlan{Pts: []pathPoint{{to, 0}}}
	}
	w = math.Max(w, 4)
	b = b.include(from).include(to)
	over := d > p.overshootMinDist && r.Bool(p.overshootP)
	if !over {
		dur := time.Duration(float64(fitts(p, d, w)) * r.Uniform(0.85, 1.15))
		dur = min(dur, p.moveCap)
		pts := sampleSegment(r, p, from, to, dur, 0, 1, b, nil)
		return movePlan{Pts: pts, Dur: pts[len(pts)-1].T}
	}
	// Overshoot: fly past the target along the line of travel (and a bit
	// to the side), pause, and come back with a short, straighter move.
	ux, uy := (to.X-from.X)/d, (to.Y-from.Y)/d
	frac := r.Uniform(p.overshootMin, p.overshootMax)
	side := r.Normal() * d * frac * 0.3
	o := b.clamp(Point{
		math.Round(to.X + ux*d*frac - uy*side),
		math.Round(to.Y + uy*d*frac + ux*side),
	})
	d1, d2 := dist(from, o), dist(o, to)
	t1 := time.Duration(float64(fitts(p, d1, w*2)) * r.Uniform(0.85, 1.15))
	pause := time.Duration(r.Tri(float64(p.correctMin), float64(p.correctMax)))
	t2 := time.Duration(float64(fitts(p, d2, w)) * r.Uniform(0.85, 1.15))
	if total := t1 + pause + t2; total > p.moveCap {
		k := float64(p.moveCap) / float64(total)
		t1, pause, t2 = time.Duration(float64(t1)*k), time.Duration(float64(pause)*k), time.Duration(float64(t2)*k)
	}
	pts := sampleSegment(r, p, from, o, t1, 0, 1, b, nil)
	if d2 >= 0.5 {
		pts = sampleSegment(r, p, o, to, t2, pts[len(pts)-1].T+pause, 0.3, b, pts)
	} else if last := &pts[len(pts)-1]; last.P != to {
		pts = append(pts, pathPoint{to, last.T + pause})
	}
	return movePlan{Pts: pts, Dur: pts[len(pts)-1].T, Overshoot: true}
}

// sampleSegment appends the points of one curved stroke from from to to,
// starting at offset t0 and lasting about dur. bend scales the curvature.
func sampleSegment(r *RNG, p profile, from, to Point, dur, t0 time.Duration, bend float64, b rect, out []pathPoint) []pathPoint {
	d := dist(from, to)
	ux, uy := (to.X-from.X)/d, (to.Y-from.Y)/d
	px, py := -uy, ux
	side := r.Sign()
	off := math.Min(d*r.Uniform(0.05, 0.25), maxBend) * bend
	a1, a2 := r.Uniform(0.2, 0.4), r.Uniform(0.6, 0.85)
	side2 := side
	if r.Bool(0.15) { // now and then an S-shaped path
		side2 = -side
	}
	off2 := off * r.Uniform(0.2, 0.7)
	c1 := Point{from.X + ux*d*a1 + px*side*off, from.Y + uy*d*a1 + py*side*off}
	c2 := Point{from.X + ux*d*a2 + px*side2*off2, from.Y + uy*d*a2 + py*side2*off2}
	// Hand tremor grows with the distance and vanishes at both ends.
	tremor := p.tremor * math.Min(1, d/300)
	minGap := p.frameMin
	if dur < minGap {
		dur = minGap
	}
	start := len(out)
	last := from
	var t time.Duration
	for {
		t += time.Duration(r.Uniform(float64(p.frameMin), float64(p.frameMax)))
		if t >= dur {
			break
		}
		s := minJerk(float64(t) / float64(dur))
		q := bezier(from, c1, c2, to, s)
		amp := tremor * math.Sin(math.Pi*s)
		q.X += r.Normal() * amp
		q.Y += r.Normal() * amp
		q = b.clamp(Point{math.Round(q.X), math.Round(q.Y)})
		if q == last || q == to {
			continue // a mouse reports only when it moves
		}
		out = append(out, pathPoint{q, t0 + t})
		last = q
	}
	end := t0 + dur
	if n := len(out); n > start && end-out[n-1].T < minGap {
		end = out[n-1].T + minGap
	}
	return append(out, pathPoint{to, end})
}

// contains reports whether p is inside the (convex) quad, edges included.
func (q Quad) contains(p Point) bool {
	var sign float64
	for i := 0; i < 4; i++ {
		j := (i + 1) % 4
		c := (q[2*j]-q[2*i])*(p.Y-q[2*i+1]) - (q[2*j+1]-q[2*i+1])*(p.X-q[2*i])
		if c == 0 {
			continue
		}
		if sign == 0 {
			sign = c
		} else if sign*c < 0 {
			return false
		}
	}
	return true
}

// shrink returns the quad scaled by k about its center.
func (q Quad) shrink(k float64) Quad {
	c := q.Center()
	for i := 0; i < 4; i++ {
		q[2*i] = c.X + (q[2*i]-c.X)*k
		q[2*i+1] = c.Y + (q[2*i+1]-c.Y)*k
	}
	return q
}

// clickPadding is the margin of a target's box ClickPoint never picks,
// per side.
const clickPadding = 0.15

// aimRadius is how far Click strays from the point the caller passed: a
// person's aim at a spot they chose, never far enough to leave a part of
// the element the caller checked is visible and uncovered.
const aimRadius = 3.0

// inside reports whether p is in t's quad and in the viewport b.
func inside(t Target, b rect, p Point) bool {
	return t.Quad.contains(p) && p.X >= b.minX && p.Y >= b.minY && p.X <= b.maxX && p.Y <= b.maxY
}

// aimPoint picks where Click presses: within aimRadius of the caller's
// point, inside the target's quad and the viewport, in whole pixels where
// that stays inside. An exact point, or a target too small to aim in, is
// pressed as given.
func aimPoint(r *RNG, t Target, exact bool, b rect) Point {
	if exact || t.Quad.Area() < 1 {
		return t.Point
	}
	_, _, w, h := t.Quad.Bounds()
	rad := math.Min(aimRadius, 0.15*math.Min(w, h))
	if rad < 0.5 {
		return t.Point
	}
	for range 8 {
		a := r.Uniform(0, 2*math.Pi)
		d := rad * math.Sqrt(r.Float64())
		p := Point{t.Point.X + d*math.Cos(a), t.Point.Y + d*math.Sin(a)}
		if q := (Point{math.Round(p.X), math.Round(p.Y)}); inside(t, b, q) {
			return q
		}
		if inside(t, b, p) {
			return p
		}
	}
	return t.Point
}

// spreadPoint picks a point anywhere in the inner part of t, spread like a
// person's aim at the whole element (around the caller's point if that is
// in the inner part, else around the center), never in the outer margin,
// outside the box or outside the viewport.
func spreadPoint(r *RNG, t Target, exact bool, b rect) Point {
	if exact || t.Quad.Area() < 1 {
		return t.Point
	}
	inner := t.Quad.shrink(1 - 2*clickPadding)
	anchor := t.Point
	if !inner.contains(anchor) {
		anchor = t.Quad.Center()
	}
	_, _, w, h := inner.Bounds()
	round := w >= 3 && h >= 3
	ok := func(p Point) bool { return inner.contains(p) && inside(t, b, p) }
	for range 12 {
		p := Point{anchor.X + r.Normal()*w/5, anchor.Y + r.Normal()*h/5}
		if round {
			p = Point{math.Round(p.X), math.Round(p.Y)}
		}
		if ok(p) {
			return p
		}
	}
	return aimPoint(r, t, false, b)
}

// moveParams is a mouseMoved event with the buttons held.
func moveParams(p Point, mods Mods, buttons int64) cdpinput.DispatchMouseEventParams {
	btn := cdpinput.MouseButtonNone
	switch {
	case buttons&1 != 0:
		btn = cdpinput.MouseButtonLeft
	case buttons&2 != 0:
		btn = cdpinput.MouseButtonRight
	case buttons&4 != 0:
		btn = cdpinput.MouseButtonMiddle
	}
	return cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMouseMoved, X: p.X, Y: p.Y, Modifiers: int64(mods),
		Button: btn, Buttons: buttons, PointerType: cdpinput.DispatchMouseEventPointerTypeMouse,
	}
}

// minFrame is the shortest spacing of two mouse moves: a 125 Hz mouse.
const minFrame = 8 * time.Millisecond

// sendMoves sends the points of a plan, offset by off within run. When a
// deadline compresses the plan, points that would come closer than a
// mouse reports are dropped (never the last), so the path gets coarser
// rather than turning into a burst of events.
func (h *Human) sendMoves(ctx context.Context, s *cdp.Session, tb *tab, run *runner, pts []pathPoint, off time.Duration, mods Mods) error {
	bound := CallOptionsFrom(ctx).MoveTimeout
	last := time.Duration(-1 << 62)
	for i, pt := range pts {
		at := time.Duration(float64(off+pt.T) * run.scale)
		if run.scale < 1 && i < len(pts)-1 && at-last < minFrame {
			continue
		}
		last = at
		if err := run.at(off + pt.T); err != nil {
			return err
		}
		buttons := h.base.state(s).buttons
		if bound > 0 && buttons == 0 {
			mctx, cancel := context.WithTimeout(ctx, bound)
			err := h.base.mouse(mctx, s, moveParams(pt.P, mods, buttons))
			late := ctx.Err() == nil && errors.Is(mctx.Err(), context.DeadlineExceeded)
			cancel()
			if err != nil && late {
				return ErrMoveUnanswered
			}
			if err != nil {
				return err
			}
		} else if err := h.base.mouse(ctx, s, moveParams(pt.P, mods, buttons)); err != nil {
			return err
		}
		h.base.setState(s, func(ps *pointerState) { ps.at = pt.P })
		now := h.clock().Now()
		tb.mark(func(tb *tab) { tb.lastInput, tb.lastMove = now, now })
	}
	return nil
}

// ErrMoveUnanswered ends a call whose pointer move went unanswered for
// longer than CallOptions.MoveTimeout.
var ErrMoveUnanswered = errors.New("input: a pointer move was not answered in time")

// moveTo moves the pointer to to along a planned path.
func (h *Human) moveTo(ctx context.Context, s *cdp.Session, tb *tab, p profile, to Point, w float64, mods Mods) error {
	from := h.base.state(s).at
	b := h.bounds(ctx, s, tb, from, to)
	var plan movePlan
	tb.draw(func(r *RNG) { plan = planMove(r, p, from, to, w, b) })
	if len(plan.Pts) == 0 {
		return ctx.Err()
	}
	return h.sendMoves(ctx, s, tb, h.newRunner(ctx, plan.Dur), plan.Pts, 0, mods)
}

// Move implements Driver.
func (h *Human) Move(ctx context.Context, s *cdp.Session, to Point, mods Mods) error {
	_, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Move(ctx, s, to, mods)
	}
	return h.moveTo(ctx, s, h.tab(ctx, s), p, to, 40, mods)
}

// clickEv is one event of a planned click after the move.
type clickEv struct {
	kind  clickKind
	t     time.Duration
	count int  // press and release
	mod   Mods // modifier key
}

type clickKind uint8

const (
	evModDown clickKind = iota
	evPress
	evRelease
	evModUp
)

// clickPlan is a planned click: the move, then presses, releases and the
// modifier keys around them.
type clickPlan struct {
	at   Point
	move movePlan
	evs  []clickEv
	dur  time.Duration
}

var modOrder = []Mods{ModShift, ModCtrl, ModAlt, ModMeta}

// planClick plans a click of t from the pointer at from, aimed within a
// few pixels of the caller's point.
func planClick(r *RNG, p profile, from Point, t Target, o ClickOpts, exact bool, b rect) clickPlan {
	var pl clickPlan
	pl.at = aimPoint(r, t, exact, b)
	_, _, w, h := t.Quad.Bounds()
	pl.move = planMove(r, p, from, pl.at, math.Min(w, h), b)
	tm := pl.move.Dur
	dwell := time.Duration(r.Tri(float64(p.dwellMin), float64(p.dwellMax)))
	press := tm + dwell
	// Modifiers go down while hovering, the first some way into the hover.
	mt := tm + time.Duration(r.Uniform(0, float64(dwell)/2))
	for _, m := range modOrder {
		if o.Mods&m == 0 {
			continue
		}
		pl.evs = append(pl.evs, clickEv{kind: evModDown, t: mt, mod: m})
		lead := time.Duration(r.Tri(float64(p.leadMin), float64(p.leadMax)))
		press = max(press, mt+lead)
		mt += lead / 2
	}
	t0 := press
	for i := 1; i <= o.Count; i++ {
		if i > 1 {
			t0 += time.Duration(r.Tri(float64(p.clickGapMin), float64(p.clickGapMax)))
		}
		pl.evs = append(pl.evs, clickEv{kind: evPress, t: t0, count: i})
		t0 += time.Duration(r.Tri(float64(p.holdMin), float64(p.holdMax)))
		pl.evs = append(pl.evs, clickEv{kind: evRelease, t: t0, count: i})
	}
	for i := len(modOrder) - 1; i >= 0; i-- {
		if m := modOrder[i]; o.Mods&m != 0 {
			t0 += time.Duration(r.Tri(float64(p.leadMin), float64(p.leadMax)))
			pl.evs = append(pl.evs, clickEv{kind: evModUp, t: t0, mod: m})
		}
	}
	pl.dur = t0
	return pl
}

// Click implements Driver: the pointer travels to a point inside the
// target, hovers, and presses and releases Count times with the click
// count a real mouse reports (1, then 2 for a double click). Modifier keys
// are pressed around the click.
func (h *Human) Click(ctx context.Context, s *cdp.Session, t Target, o ClickOpts) (err error) {
	co, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Click(ctx, s, t, o)
	}
	if o.Button == "" {
		o.Button = Left
	}
	if o.Count < 1 {
		o.Count = 1
	}
	tb := h.tab(ctx, s)
	from := h.base.state(s).at
	b := h.bounds(ctx, s, tb, from, t.Point)
	var pl clickPlan
	tb.draw(func(r *RNG) { pl = planClick(r, p, from, t, o, co.Exact, b) })
	run := h.newRunner(ctx, pl.dur)
	if err := h.sendMoves(ctx, s, tb, run, pl.move.Pts, 0, 0); err != nil {
		return err
	}
	var held Mods
	var down []Chord
	pressed := false
	defer func() {
		if err == nil {
			return
		}
		if pressed {
			h.base.releaseButton(ctx, s, o.Button)
		}
		h.releaseKeys(ctx, s, down)
	}()
	for _, ev := range pl.evs {
		if err := run.at(ev.t); err != nil {
			return err
		}
		switch ev.kind {
		case evModDown:
			mk, _ := LookupKey(modifierKeyName(ev.mod))
			held |= ev.mod
			c := Chord{Mods: held, Key: mk}
			down = append(down, c)
			if err := h.sendKey(ctx, s, c, true); err != nil {
				return err
			}
		case evModUp:
			mk, _ := LookupKey(modifierKeyName(ev.mod))
			held &^= ev.mod
			down = dropKey(down, mk.Code)
			if err := h.sendKey(ctx, s, Chord{Mods: held, Key: mk}, false); err != nil {
				return err
			}
		case evPress:
			pressed = true
			if err := h.press(ctx, s, tb, pl.at, o.Button, held, ev.count); err != nil {
				return err
			}
		case evRelease:
			pressed = false
			if err := h.release(ctx, s, tb, pl.at, o.Button, held, ev.count); err != nil {
				return err
			}
		}
	}
	return nil
}

func dropKey(down []Chord, code string) []Chord {
	for i := len(down) - 1; i >= 0; i-- {
		if down[i].Key.Code == code {
			return append(down[:i], down[i+1:]...)
		}
	}
	return down
}

// press sends a button press, recording it first: a press in flight when
// the caller gives up may still reach the page, and must be released.
func (h *Human) press(ctx context.Context, s *cdp.Session, tb *tab, at Point, b Button, mods Mods, count int) error {
	buttons := h.base.state(s).buttons | buttonBit(b)
	h.base.setState(s, func(ps *pointerState) { ps.at, ps.buttons = at, buttons })
	now := h.clock().Now()
	tb.mark(func(tb *tab) { tb.lastInput, tb.lastPress = now, now })
	return h.base.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMousePressed, X: at.X, Y: at.Y, Modifiers: int64(mods), Button: mouseButton(b),
		Buttons: buttons, ClickCount: int64(count), PointerType: cdpinput.DispatchMouseEventPointerTypeMouse,
	})
}

// release sends a button release, recorded first (a release in flight
// still reaches the page and must not be sent again).
func (h *Human) release(ctx context.Context, s *cdp.Session, tb *tab, at Point, b Button, mods Mods, count int) error {
	buttons := h.base.state(s).buttons &^ buttonBit(b)
	h.base.setState(s, func(ps *pointerState) { ps.at, ps.buttons = at, buttons })
	now := h.clock().Now()
	tb.mark(func(tb *tab) { tb.lastInput = now })
	return h.base.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMouseReleased, X: at.X, Y: at.Y, Modifiers: int64(mods), Button: mouseButton(b),
		Buttons: buttons, ClickCount: int64(count), PointerType: cdpinput.DispatchMouseEventPointerTypeMouse,
	})
}

// waitSince waits until d after since (no wait if that has passed).
func (h *Human) waitSince(ctx context.Context, since time.Time, d time.Duration) error {
	if since.IsZero() {
		return ctx.Err()
	}
	wait := since.Add(d).Sub(h.clock().Now())
	wait = time.Duration(float64(wait) * deadlineScale(ctx, wait))
	return h.clock().Sleep(ctx, wait)
}

// settle waits a short human gap since the last input of any kind, so a
// press or a wheel turn never follows a key event in the same instant.
func (h *Human) settle(ctx context.Context, tb *tab, p profile) error {
	var gap time.Duration
	tb.draw(func(r *RNG) { gap = time.Duration(r.Tri(float64(p.leadMin), float64(p.leadMax))) })
	lastInput, _, _ := tb.times()
	return h.waitSince(ctx, lastInput, gap)
}

// Down implements Driver: the pointer travels to at if it is elsewhere and
// rests there a moment before the press.
func (h *Human) Down(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error {
	_, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Down(ctx, s, at, b, mods, count)
	}
	if count < 1 {
		count = 1
	}
	tb := h.tab(ctx, s)
	if h.base.state(s).at != at {
		if err := h.moveTo(ctx, s, tb, p, at, 20, mods); err != nil {
			return err
		}
	}
	var dwell time.Duration
	tb.draw(func(r *RNG) { dwell = time.Duration(r.Tri(float64(p.dwellMin), float64(p.dwellMax))) })
	_, lastMove, _ := tb.times()
	if err := h.waitSince(ctx, lastMove, dwell); err != nil {
		return err
	}
	if err := h.settle(ctx, tb, p); err != nil {
		return err
	}
	return h.press(ctx, s, tb, at, b, mods, count)
}

// Up implements Driver: the button is held for a human time since its
// press (travelling to at with it held if at is elsewhere). If the caller
// gives up while waiting, the button is released anyway: it must not stay
// down.
func (h *Human) Up(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error {
	_, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Up(ctx, s, at, b, mods, count)
	}
	if count < 1 {
		count = 1
	}
	tb := h.tab(ctx, s)
	err := func() error {
		if h.base.state(s).at != at {
			if err := h.moveTo(ctx, s, tb, p, at, 20, mods); err != nil {
				return err
			}
		}
		var hold time.Duration
		tb.draw(func(r *RNG) { hold = time.Duration(r.Tri(float64(p.holdMin), float64(p.holdMax))) })
		_, _, lastPress := tb.times()
		return h.waitSince(ctx, lastPress, hold)
	}()
	if err != nil {
		h.base.releaseButton(ctx, s, b)
		return err
	}
	return h.release(ctx, s, tb, at, b, mods, count)
}

// Drag implements Driver with Plain's drag (which also handles HTML
// drag-and-drop) paced by a humanized timing: the pointer travels to the
// source, rests, presses, holds, travels to the target and rests before
// letting go.
func (h *Human) Drag(ctx context.Context, s *cdp.Session, from, to Target, steps int) (DragResult, error) {
	co, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Drag(ctx, s, from, to, steps)
	}
	tb := h.tab(ctx, s)
	from0 := h.base.state(s).at
	dt := &dragTiming{h: h, tb: tb, p: p, exact: co.Exact, b: h.bounds(ctx, s, tb, from0, from.Point, to.Point)}
	d := &Plain{Timing: dt, Platform: h.o.Platform, share: h.base}
	res, err := d.Drag(ctx, s, from, to, steps)
	now := h.clock().Now()
	tb.mark(func(tb *tab) { tb.lastInput, tb.lastMove = now, now })
	return res, err
}

// dragTiming paces Plain's drag like a person.
type dragTiming struct {
	h     *Human
	tb    *tab
	p     profile
	exact bool
	b     rect

	plan    movePlan
	off     time.Duration // hold before the first move
	run     *runner
	pressed bool // the last event was the press: hold before moving
}

func (d *dragTiming) Path(from, to Point, _ int) []Point {
	d.tb.draw(func(r *RNG) { d.plan = planMove(r, d.p, from, to, 20, d.b) })
	if len(d.plan.Pts) == 0 {
		d.plan = movePlan{Pts: []pathPoint{{to, 0}}}
	}
	out := make([]Point, len(d.plan.Pts))
	for i, pt := range d.plan.Pts {
		out[i] = pt.P
	}
	return out
}

func (d *dragTiming) Before(ctx context.Context, st Step) error {
	clk := d.h.clock()
	var wait time.Duration
	switch st.Kind {
	case StepMove:
		switch st.Index {
		case 0:
			// A drag holds the button a moment before it starts moving.
			d.off = 0
			if d.pressed {
				d.tb.draw(func(r *RNG) { d.off = time.Duration(r.Tri(float64(d.p.holdMin), float64(d.p.holdMax))) })
			}
			d.pressed = false
			d.run = d.h.newRunner(ctx, d.off+d.plan.Dur)
		case 1:
			// The first move of a drag waits for the page to start an HTML
			// drag; carry on from there at the planned pace rather than
			// catching up in a burst.
			if d.run != nil && len(d.plan.Pts) > 0 {
				first := time.Duration(float64(d.off+d.plan.Pts[0].T) * d.run.scale)
				d.run.start = clk.Now().Add(-first)
			}
		}
		if d.run == nil || st.Index >= len(d.plan.Pts) {
			return ctx.Err()
		}
		return d.run.at(d.off + d.plan.Pts[st.Index].T)
	case StepDown:
		d.tb.draw(func(r *RNG) { wait = time.Duration(r.Tri(float64(d.p.dwellMin), float64(d.p.dwellMax))) })
		d.pressed = true
	case StepUp:
		d.tb.draw(func(r *RNG) { wait = time.Duration(r.Tri(float64(d.p.dwellMin)/2, float64(d.p.dwellMax)/2)) })
	default:
		return ctx.Err()
	}
	return clk.Sleep(ctx, time.Duration(float64(wait)*deadlineScale(ctx, wait)))
}

func (d *dragTiming) ChoosePoint(t Target) Point {
	var p Point
	d.tb.draw(func(r *RNG) { p = aimPoint(r, t, d.exact, d.b) })
	return p
}
