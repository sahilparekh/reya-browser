package input

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// vclock is a virtual clock: sleeping advances it at once, so timed event
// streams are exact and tests take no wall time.
type vclock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  int
	onSleep func(n int) // called after each sleep
}

func newVClock() *vclock { return &vclock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }

func (c *vclock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *vclock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if d > 0 {
		c.now = c.now.Add(d)
	}
	c.sleeps++
	n, hook := c.sleeps, c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return ctx.Err()
}

// ev is one input event the fake browser received, at virtual time T.
type ev struct {
	T           time.Duration
	Method      string
	Type        string   `json:"type"`
	X           float64  `json:"x"`
	Y           float64  `json:"y"`
	Button      string   `json:"button"`
	Buttons     int64    `json:"buttons"`
	ClickCount  int64    `json:"clickCount"`
	Modifiers   int64    `json:"modifiers"`
	DeltaX      float64  `json:"deltaX"`
	DeltaY      float64  `json:"deltaY"`
	PointerType string   `json:"pointerType"`
	Force       float64  `json:"force"`
	Key         string   `json:"key"`
	Code        string   `json:"code"`
	Text        string   `json:"text"`
	Location    int64    `json:"location"`
	Commands    []string `json:"commands"`
}

func (e ev) String() string {
	switch e.Method {
	case "Input.dispatchKeyEvent":
		return fmt.Sprintf("%v key %s %s %q", e.T, e.Type, e.Code, e.Text)
	case "Input.insertText":
		return fmt.Sprintf("%v insert %q", e.T, e.Text)
	}
	return fmt.Sprintf("%v %s (%g,%g) b=%s/%d n=%d d=(%g,%g)", e.T, e.Type, e.X, e.Y, e.Button, e.Buttons, e.ClickCount, e.DeltaX, e.DeltaY)
}

type rig struct {
	conn  *cdp.Conn
	s     *cdp.Session
	clk   *vclock
	fake  *cdptest.Browser
	mu    sync.Mutex
	evs   []ev
	start time.Time
	fail  func(ev) error // makes the browser answer an event with an error
}

func newRig(t *testing.T) *rig {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	r := &rig{clk: newVClock(), fake: fake, conn: conn}
	r.start = r.clk.Now()
	for _, m := range []string{"Input.dispatchMouseEvent", "Input.dispatchKeyEvent", "Input.insertText"} {
		fake.Handle(m, func(q cdptest.Request) (any, error) {
			var e ev
			if err := q.Decode(&e); err != nil {
				return nil, err
			}
			e.Method = q.Method
			e.T = r.clk.Now().Sub(r.start)
			r.mu.Lock()
			r.evs = append(r.evs, e)
			fail := r.fail
			r.mu.Unlock()
			if fail != nil {
				if err := fail(e); err != nil {
					return nil, &cdptest.Error{Code: -32000, Message: err.Error()}
				}
			}
			return nil, nil
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	r.s = s
	return r
}

func (r *rig) human(mode Mode, seed uint64, plat Platform) *Human {
	return NewHuman(HumanOptions{Mode: mode, Seed: seed, Platform: plat, Clock: r.clk})
}

func (r *rig) events() []ev {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ev(nil), r.evs...)
}

func (r *rig) reset() {
	r.mu.Lock()
	r.evs = nil
	r.mu.Unlock()
}

func tctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func box(x, y, w, h float64) Target {
	q := Quad{x, y, x + w, y, x + w, y + h, x, y + h}
	return Target{Quad: q, Point: q.Center()}
}

func ofType(evs []ev, typ string) []ev {
	var out []ev
	for _, e := range evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// typed replays key and text events the way a text field would and
// returns the resulting value.
func typed(evs []ev) string {
	var out []rune
	for _, e := range evs {
		switch {
		case e.Method == "Input.insertText":
			out = append(out, []rune(e.Text)...)
		case e.Method == "Input.dispatchKeyEvent" && e.Type == "keyDown" && e.Text != "":
			t := e.Text
			if t == "\r" {
				t = "\n"
			}
			out = append(out, []rune(t)...)
		case e.Method == "Input.dispatchKeyEvent" && e.Type == "rawKeyDown" && e.Code == "Backspace":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		}
	}
	return string(out)
}

// balanced fails unless every key that went down came up, in order.
func balanced(t *testing.T, evs []ev) {
	t.Helper()
	down := map[string]int{}
	for _, e := range evs {
		if e.Method != "Input.dispatchKeyEvent" {
			continue
		}
		if e.Type == "keyUp" {
			if down[e.Code] == 0 {
				t.Fatalf("%s up without down: %v", e.Code, evs)
			}
			down[e.Code]--
		} else {
			down[e.Code]++
		}
	}
	for c, n := range down {
		if n != 0 {
			t.Fatalf("%s left down", c)
		}
	}
}

func monotonic(t *testing.T, evs []ev) {
	t.Helper()
	for i := 1; i < len(evs); i++ {
		if evs[i].T < evs[i-1].T {
			t.Fatalf("time goes back at %d: %v then %v", i, evs[i-1], evs[i])
		}
	}
}

func TestParseModeAndBudgets(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeFast, "off": ModeOff, "Instant": ModeOff, "plain": ModeOff,
		"fast": ModeFast, "careful": ModeCareful, "human": ModeCareful} {
		if m, err := ParseMode(in); err != nil || m != want {
			t.Errorf("ParseMode(%q) = %v %v", in, m, err)
		}
	}
	if _, err := ParseMode("turbo"); err == nil {
		t.Error("unknown mode accepted")
	}
	if b := ModeOff.Budget(); b != (Budget{}) || b.Click(2, ModCtrl) != 0 || b.Type(10, false) != 0 {
		t.Errorf("off budget %+v", b)
	}
	f, c := ModeFast.Budget(), ModeCareful.Budget()
	if !(f.Click(1, 0) < c.Click(1, 0) && f.Type(20, false) < c.Type(20, false) && f.Scroll() < c.Scroll()) {
		t.Errorf("careful should be slower: %+v %+v", f, c)
	}
	if c.Type(10_000, true) != sensitiveMax || c.Type(10_000, false) != c.TypeMax {
		t.Errorf("caps: %v %v", c.Type(10_000, true), c.Type(10_000, false))
	}
	if f.Click(2, ModCtrl|ModShift) <= f.Click(1, 0) {
		t.Error("click budget ignores count and modifiers")
	}
}

func TestRNGDeterministic(t *testing.T) {
	a, b, c := NewRNG(42), NewRNG(42), NewRNG(43)
	same, diff := true, false
	for range 100 {
		x, y, z := a.Uint64(), b.Uint64(), c.Uint64()
		same = same && x == y
		diff = diff || x != z
	}
	if !same || !diff {
		t.Fatal("same seed must repeat, different seeds must differ")
	}
	// Pinned values: the stream must never change between versions.
	r := NewRNG(1)
	if got := []uint64{r.Uint64(), r.Uint64()}; got[0] != 0xb3f2af6d0fc710c5 || got[1] != 0x853b559647364cea {
		t.Fatalf("stream changed: %#x", got)
	}
	if MixSeed(1, "tab:0") == MixSeed(1, "tab:1") || MixSeed(1, "x") == MixSeed(2, "x") {
		t.Fatal("MixSeed collides")
	}
	var sum, sq float64
	n := 20000
	for range n {
		x := r.Normal()
		sum += x
		sq += x * x
	}
	if m, v := sum/float64(n), sq/float64(n); math.Abs(m) > 0.05 || math.Abs(v-1) > 0.05 {
		t.Fatalf("normal: mean %v var %v", m, v)
	}
}

// The planner for many seeded paths: exact endpoint, mouse report spacing,
// durations around Fitts's law, overshoot as often as configured, and
// nothing outside the viewport.
func TestPlanMoveProperties(t *testing.T) {
	bounds := rect{0, 0, 1919, 1079}
	for _, m := range []Mode{ModeFast, ModeCareful} {
		p := profileFor(m, 1)
		for _, d := range []float64{50, 300, 1200} {
			r := NewRNG(MixSeed(7, string(m)+fmt.Sprint(d)))
			overs, eligible := 0, 0
			const n = 1000
			for i := range n {
				from := Point{100, 500}
				to := Point{100 + d, 500}
				const w = 40.0
				pl := planMove(r, p, from, to, w, bounds)
				if len(pl.Pts) < 2 {
					t.Fatalf("%s d=%v: %d points", m, d, len(pl.Pts))
				}
				if last := pl.Pts[len(pl.Pts)-1]; last.P != to || last.T != pl.Dur {
					t.Fatalf("%s d=%v: ends at %v", m, d, last)
				}
				prev := pathPoint{from, 0}
				for j, pt := range pl.Pts {
					if j > 0 && pt.T-prev.T < p.frameMin {
						t.Fatalf("%s d=%v: gap %v < %v", m, d, pt.T-prev.T, p.frameMin)
					}
					if pt.P == prev.P {
						t.Fatalf("%s d=%v: a move to the same point", m, d)
					}
					if pt.P.X < 0 || pt.P.Y < 0 || pt.P.X > bounds.maxX || pt.P.Y > bounds.maxY {
						t.Fatalf("%s d=%v: %v outside the viewport", m, d, pt.P)
					}
					// Curved, but never wild: within the bend limit of the line.
					if math.Abs(pt.P.Y-500) > maxBend*0.8+4*p.tremor+d*p.overshootMax {
						t.Fatalf("%s d=%v: %v strays from the line", m, d, pt.P)
					}
					if pt.P.X < from.X-maxBend || pt.P.X > to.X*(1+p.overshootMax)+maxBend {
						t.Fatalf("%s d=%v: %v strays along the line", m, d, pt.P)
					}
					prev = pt
				}
				if pl.Dur > p.moveCap+p.frameMin {
					t.Fatalf("%s d=%v: %v over the cap", m, d, pl.Dur)
				}
				if d > p.overshootMinDist {
					eligible++
					if pl.Overshoot {
						overs++
					}
				} else if pl.Overshoot {
					t.Fatalf("%s d=%v: overshoot below the distance threshold", m, d)
				}
				if !pl.Overshoot && i < n {
					want := fitts(p, d, w)
					if pl.Dur < time.Duration(float64(want)*0.8) || pl.Dur > time.Duration(float64(want)*1.2)+p.frameMin {
						t.Fatalf("%s d=%v: %v not within 20%% of %v", m, d, pl.Dur, want)
					}
				}
			}
			if eligible > 0 {
				if rate := float64(overs) / float64(eligible); math.Abs(rate-p.overshootP) > 0.05 {
					t.Errorf("%s d=%v: overshoot rate %.3f, want %.2f±0.05", m, d, rate, p.overshootP)
				}
			}
		}
	}
	// Off: one move straight to the target.
	if pl := planMove(NewRNG(1), profileFor(ModeOff, 1), Point{0, 0}, Point{300, 300}, 10, bounds); len(pl.Pts) != 1 {
		t.Fatalf("off: %v", pl)
	}
}

// The velocity profile rises and falls: the middle of a long move is
// covered faster than its ends.
func TestPlanMoveVelocityBell(t *testing.T) {
	p := profileFor(ModeFast, 1)
	r := NewRNG(3)
	var startV, midV float64
	n := 0
	for range 300 {
		pl := planMove(r, p, Point{100, 100}, Point{1100, 100}, 40, rect{0, 0, 2000, 2000})
		if pl.Overshoot || len(pl.Pts) < 12 {
			continue
		}
		v := func(i int) float64 {
			a, b := pl.Pts[i-1], pl.Pts[i]
			return dist(a.P, b.P) / float64(b.T-a.T)
		}
		startV += v(1)
		midV += v(len(pl.Pts) / 2)
		n++
	}
	if n < 50 || midV < 2*startV {
		t.Fatalf("no bell: start %v mid %v over %d paths", startV, midV, n)
	}
}

var open = rect{0, 0, math.Inf(1), math.Inf(1)}

// Click aims within a few pixels of the caller's point, inside the box and
// the viewport; an exact point is never moved.
func TestAimPoint(t *testing.T) {
	r := NewRNG(12)
	tg := box(-50, 100, 200, 40)
	tg.Point = Point{2, 104} // near the viewport's left edge and the box's top
	vp := rect{0, 0, 799, 599}
	moved := 0
	for range 2000 {
		p := aimPoint(r, tg, false, vp)
		if dist(p, tg.Point) > aimRadius+math.Sqrt2/2 || !inside(tg, vp, p) {
			t.Fatalf("%v strays from %v", p, tg.Point)
		}
		if p != tg.Point {
			moved++
		}
	}
	if moved < 1000 {
		t.Fatalf("aim never varies: %d of 2000 moved", moved)
	}
	if p := aimPoint(r, tg, true, vp); p != tg.Point {
		t.Fatalf("exact moved to %v", p)
	}
}

func TestChoosePointInsideAndSpread(t *testing.T) {
	r := NewRNG(11)
	tg := box(200, 100, 120, 40)
	inner := tg.Quad.shrink(1 - 2*clickPadding)
	var sx, sy, sxx, syy float64
	center := 0
	const n = 2000
	for range n {
		p := spreadPoint(r, tg, false, open)
		if !inner.contains(p) || !tg.Quad.contains(p) {
			t.Fatalf("%v outside the padded box", p)
		}
		if p == tg.Quad.Center() {
			center++
		}
		sx += p.X
		sy += p.Y
		sxx += p.X * p.X
		syy += p.Y * p.Y
	}
	sdx := math.Sqrt(sxx/n - (sx/n)*(sx/n))
	sdy := math.Sqrt(syy/n - (sy/n)*(sy/n))
	if sdx < 2 || sdy < 2 {
		t.Errorf("points too tight: sd %v %v", sdx, sdy)
	}
	if center > n/20 {
		t.Errorf("exact center %d times of %d", center, n)
	}
	if p := spreadPoint(r, tg, true, open); p != tg.Point {
		t.Errorf("exact: %v", p)
	}
	// A rotated quad: still inside.
	rot := Target{Quad: Quad{100, 50, 150, 100, 100, 150, 50, 100}}
	rot.Point = rot.Quad.Center()
	for range 500 {
		if p := spreadPoint(r, rot, false, open); !rot.Quad.contains(p) {
			t.Fatalf("%v outside the rotated quad", p)
		}
	}
	// A tiny box: inside, never rounded out of it.
	tiny := box(10.3, 10.3, 2, 2)
	for range 100 {
		if p := spreadPoint(r, tiny, false, open); !tiny.Quad.contains(p) {
			t.Fatalf("%v outside the tiny box", p)
		}
	}
}

func TestHumanClickStream(t *testing.T) {
	for _, m := range []Mode{ModeFast, ModeCareful} {
		t.Run(string(m), func(t *testing.T) {
			rg := newRig(t)
			h := rg.human(m, 99, "linux")
			ctx := tctx(t)
			tg := box(600, 400, 100, 30)
			if err := h.Click(ctx, rg.s, tg, ClickOpts{}); err != nil {
				t.Fatal(err)
			}
			evs := rg.events()
			monotonic(t, evs)
			moves := ofType(evs, "mouseMoved")
			if len(moves) < 5 {
				t.Fatalf("want a mousemove trail, got %v", evs)
			}
			down, up := ofType(evs, "mousePressed"), ofType(evs, "mouseReleased")
			if len(down) != 1 || len(up) != 1 {
				t.Fatalf("press/release: %v", evs)
			}
			last := moves[len(moves)-1]
			if last.X != down[0].X || last.Y != down[0].Y || up[0].X != down[0].X {
				t.Fatalf("pointer jumped before the press: %v %v %v", last, down[0], up[0])
			}
			if !tg.Quad.shrink(1 - 2*clickPadding).contains(Point{down[0].X, down[0].Y}) {
				t.Fatalf("press outside the target: %v", down[0])
			}
			for _, e := range moves {
				if e.Buttons != 0 || e.PointerType != "mouse" {
					t.Fatalf("move %v", e)
				}
			}
			if down[0].Buttons != 1 || down[0].Button != "left" || down[0].ClickCount != 1 || up[0].Buttons != 0 || up[0].ClickCount != 1 {
				t.Fatalf("buttons: %v %v", down[0], up[0])
			}
			p := profileFor(m, 1)
			if dwell := down[0].T - last.T; dwell < p.dwellMin || dwell > p.dwellMax {
				t.Fatalf("dwell %v", dwell)
			}
			if hold := up[0].T - down[0].T; hold < p.holdMin || hold > p.holdMax {
				t.Fatalf("hold %v", hold)
			}
			for i := 1; i < len(moves); i++ {
				if moves[i].T-moves[i-1].T < 8*time.Millisecond {
					t.Fatalf("moves %v apart", moves[i].T-moves[i-1].T)
				}
			}
			if total := up[0].T; total > budgetOf(p).Click(1, 0) {
				t.Fatalf("click took %v, over its budget", total)
			}
			if pos := h.Position(rg.s); pos != (Point{down[0].X, down[0].Y}) {
				t.Fatalf("cursor state %v", pos)
			}
		})
	}
}

// Consecutive actions start where the pointer is: no jump between them.
func TestHumanNoTeleportBetweenActions(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeCareful, 5, "linux")
	ctx := tctx(t)
	prev := h.Position(rg.s)
	if prev == (Point{}) {
		// The first use places the pointer in the upper middle.
		h.tab(ctx, rg.s)
		prev = h.Position(rg.s)
	}
	if prev.X < 1280*0.3-1 || prev.X > 1280*0.7+1 || prev.Y < 720*0.12-1 || prev.Y > 720*0.35+1 {
		t.Fatalf("start %v not in the upper middle", prev)
	}
	targets := []Target{box(50, 600, 80, 30), box(1100, 80, 60, 20), box(500, 300, 200, 50), box(52, 602, 76, 26)}
	for i, tg := range targets {
		rg.reset()
		if err := h.Click(ctx, rg.s, tg, ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		evs := rg.events()
		first := evs[0]
		d := dist(prev, Point{first.X, first.Y})
		if first.Type == "mouseMoved" && d > 0.2*dist(prev, tg.Quad.Center())+15 {
			t.Fatalf("action %d: first move %v is %v px from where the pointer was (%v)", i, first, d, prev)
		}
		if first.Type == "mousePressed" && d != 0 {
			t.Fatalf("action %d pressed away from the pointer", i)
		}
		last := evs[len(evs)-1]
		prev = Point{last.X, last.Y}
	}
	// Wheel and low-level moves continue from there too.
	rg.reset()
	if err := h.Wheel(ctx, rg.s, Point{700, 500}, 0, 400); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	if d := dist(prev, Point{evs[0].X, evs[0].Y}); d > 0.2*dist(prev, Point{700, 500})+15 {
		t.Fatalf("wheel's move starts %v px away", d)
	}
}

func TestHumanDoubleRightClickWithModifier(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 1, "linux")
	ctx := tctx(t)
	if err := h.Click(ctx, rg.s, box(300, 300, 50, 50), ClickOpts{Button: Right, Count: 2, Mods: ModCtrl}); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	monotonic(t, evs)
	balanced(t, evs)
	var seq []string
	for _, e := range evs {
		switch e.Type {
		case "mousePressed", "mouseReleased":
			seq = append(seq, fmt.Sprintf("%s%d/%d/m%d", e.Type, e.ClickCount, e.Buttons, e.Modifiers))
			if e.Button != "right" {
				t.Fatalf("button %v", e)
			}
		case "rawKeyDown", "keyUp":
			seq = append(seq, e.Type+":"+e.Code)
		}
	}
	want := "[rawKeyDown:ControlLeft mousePressed1/2/m2 mouseReleased1/0/m2 mousePressed2/2/m2 mouseReleased2/0/m2 keyUp:ControlLeft]"
	if got := fmt.Sprint(seq); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	pr := ofType(evs, "mousePressed")
	rl := ofType(evs, "mouseReleased")
	p := profileFor(ModeFast, 1)
	if gap := pr[1].T - rl[0].T; gap < p.clickGapMin || gap > p.clickGapMax {
		t.Fatalf("double click gap %v", gap)
	}
	if pr[0].X != pr[1].X || pr[0].Y != pr[1].Y {
		t.Fatal("double click moved")
	}
}

// A drag made of low-level calls: moves while the button is held say so.
func TestHumanLowLevelDragButtons(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 2, "linux")
	ctx := tctx(t)
	if err := h.Down(ctx, rg.s, Point{100, 100}, Left, 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.Move(ctx, rg.s, Point{400, 260}, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Up(ctx, rg.s, Point{400, 260}, Left, 0, 1); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	monotonic(t, evs)
	pressed := false
	for _, e := range evs {
		switch e.Type {
		case "mousePressed":
			pressed = true
		case "mouseReleased":
			pressed = false
			if e.Buttons != 0 {
				t.Fatalf("release %v", e)
			}
		case "mouseMoved":
			if pressed && (e.Buttons != 1 || e.Button != "left") {
				t.Fatalf("held move %v", e)
			}
			if !pressed && e.Buttons != 0 {
				t.Fatalf("free move %v", e)
			}
		}
	}
	if len(ofType(evs, "mousePressed")) != 1 || len(ofType(evs, "mouseReleased")) != 1 {
		t.Fatalf("%v", evs)
	}
}

func TestHumanTypeText(t *testing.T) {
	const text = "Hello, World! ü日本\nOK"
	for _, m := range []Mode{ModeOff, ModeFast, ModeCareful} {
		for _, typos := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s typos=%v", m, typos), func(t *testing.T) {
				rg := newRig(t)
				h := rg.human(m, 4, "linux")
				ctx := WithCallOptions(tctx(t), CallOptions{Typos: typos})
				if err := h.TypeText(ctx, rg.s, text); err != nil {
					t.Fatal(err)
				}
				evs := rg.events()
				monotonic(t, evs)
				balanced(t, evs)
				if got := typed(evs); got != text {
					t.Fatalf("typed %q", got)
				}
				var inserts []string
				for _, e := range evs {
					if e.Method == "Input.insertText" {
						inserts = append(inserts, e.Text)
					}
				}
				if m != ModeOff && fmt.Sprint(inserts) != "[ü日本]" {
					t.Fatalf("inserted %q", inserts)
				}
				// Shift is down around every capital and '!'.
				shift := false
				for _, e := range evs {
					if strings.HasPrefix(e.Code, "Shift") {
						shift = e.Type != "keyUp"
						continue
					}
					if e.Type == "keyDown" && e.Text != "" {
						needs := e.Text == "!" || strings.ToUpper(e.Text) == e.Text && strings.ToLower(e.Text) != e.Text
						if needs != shift {
							t.Fatalf("%q typed with shift=%v", e.Text, shift)
						}
						if needs && e.Modifiers&int64(ModShift) == 0 {
							t.Fatalf("%q without the Shift modifier", e.Text)
						}
					}
				}
				if m == ModeOff {
					return
				}
				p := profileFor(m, 1)
				if total := evs[len(evs)-1].T; total > budgetOf(p).Type(len([]rune(text)), false) {
					t.Fatalf("took %v", total)
				}
				// Keys are held for a human time.
				var downAt time.Duration
				for _, e := range evs {
					if e.Code == "KeyL" && e.Type == "keyDown" {
						downAt = e.T
					}
					if e.Code == "KeyL" && e.Type == "keyUp" {
						if hold := e.T - downAt; hold < p.keyHoldMin || hold > p.keyHoldMax {
							t.Fatalf("hold %v", hold)
						}
					}
				}
			})
		}
	}
}

// Shift is the one on the other hand from the key.
func TestHumanShiftSide(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 4, "linux")
	if err := h.TypeText(tctx(t), rg.s, "A J"); err != nil {
		t.Fatal(err)
	}
	var shifts []string
	for _, e := range rg.events() {
		if e.Type == "rawKeyDown" && strings.HasPrefix(e.Code, "Shift") {
			shifts = append(shifts, fmt.Sprintf("%s/%d", e.Code, e.Location))
		}
	}
	if fmt.Sprint(shifts) != "[ShiftRight/2 ShiftLeft/1]" {
		t.Fatalf("shifts %v", shifts)
	}
}

// Over many seeds, careful typing with typos allowed makes about as many
// mistakes as configured and always ends with the exact text.
func TestTypoRateAndCorrection(t *testing.T) {
	p := profileFor(ModeCareful, 1)
	text := strings.Repeat("the quick brown fox jumps over the lazy dog ", 5)
	letters := 0
	for _, r := range text {
		if r != ' ' {
			letters++
		}
	}
	mistakes := 0
	const n = 200
	for seed := range uint64(n) {
		plan := planType(NewRNG(seed), p, text, false, true)
		var out []rune
		for _, st := range plan {
			switch {
			case st.key.Code == "Backspace":
				out = out[:len(out)-1]
				if !st.mistake {
					t.Fatal("a Backspace not marked as a correction")
				}
			case st.kind == strokeText:
				out = append(out, []rune(st.text)...)
			default:
				out = append(out, []rune(st.key.Text)...)
			}
		}
		if string(out) != text {
			t.Fatalf("seed %d typed %q", seed, string(out))
		}
		for i, st := range plan {
			if st.key.Code == "Backspace" && (i == 0 || plan[i-1].key.Code != "Backspace") {
				mistakes++
				if st.wait < p.noticeMin {
					t.Fatalf("correction after %v", st.wait)
				}
			}
		}
	}
	rate := float64(mistakes) / float64(n*letters)
	if rate < p.typoRate*0.6 || rate > p.typoRate*1.6 {
		t.Fatalf("typo rate %.4f, want about %.3f", rate, p.typoRate)
	}
}

func TestSensitiveText(t *testing.T) {
	const secret = "Sup3r$ecret-Passw0rd!xyz"
	for _, m := range []Mode{ModeFast, ModeCareful} {
		for seed := range uint64(50) {
			plan := planType(NewRNG(seed), profileFor(m, 2), secret, true, true)
			var total time.Duration
			for _, st := range plan {
				total += st.span()
				if st.mistake || st.key.Code == "Backspace" {
					t.Fatalf("%s seed %d: a typo in sensitive text", m, seed)
				}
			}
			if total > sensitiveMax {
				t.Fatalf("%s: %v", m, total)
			}
			if s := fmt.Sprint(plan); strings.ContainsAny(s, "S$P!") {
				t.Fatalf("a plan prints what it types: %s", s)
			}
		}
	}
	// Through the driver: exact, no Backspace, and a failure names nothing.
	rg := newRig(t)
	h := rg.human(ModeCareful, 8, "linux")
	ctx := WithCallOptions(tctx(t), CallOptions{Sensitive: true, Typos: true})
	if err := h.TypeText(ctx, rg.s, secret); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	if got := typed(evs); got != secret {
		t.Fatal("sensitive text not typed exactly")
	}
	for _, e := range evs {
		if e.Code == "Backspace" {
			t.Fatal("Backspace in sensitive typing")
		}
	}
	if evs[len(evs)-1].T > sensitiveMax+time.Second {
		t.Fatalf("sensitive typing took %v", evs[len(evs)-1].T)
	}
	rg.reset()
	rg.fail = func(e ev) error {
		if e.Code == "KeyC" {
			return errors.New("boom")
		}
		return nil
	}
	err := h.TypeText(ctx, rg.s, secret)
	if err == nil {
		t.Fatal("no error")
	}
	if msg := fmt.Sprintf("%v %+v", err, err); strings.Contains(msg, "ecret") || strings.Contains(msg, "Passw") {
		t.Fatalf("error shows the secret: %s", msg)
	}
	rg.fail = nil
	balanced(t, rg.events())
}

// The caller's checkpoint runs before every character, and its error stops
// typing with nothing left held.
func TestCheckpoint(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 8, "linux")
	calls := 0
	stop := errors.New("focus moved")
	ctx := WithCallOptions(tctx(t), CallOptions{Sensitive: true, Checkpoint: func(context.Context) error {
		calls++
		if calls == 3 {
			return stop
		}
		return nil
	}})
	if err := h.TypeText(ctx, rg.s, "ABCDEF"); !errors.Is(err, stop) {
		t.Fatalf("err %v", err)
	}
	evs := rg.events()
	balanced(t, evs)
	if got := typed(evs); got != "AB" {
		t.Fatalf("typed %q before the checkpoint failed", got)
	}
	// Each piece is its own call: the pieces before stay typed, nothing is
	// buffered for later.
	calls = -100
	rg.reset()
	for _, piece := range []string{"ab", "CD", "ef"} {
		if err := h.TypeText(ctx, rg.s, piece); err != nil {
			t.Fatal(err)
		}
		if got := typed(rg.events()); !strings.HasSuffix(got, piece) {
			t.Fatalf("piece %q not typed by its own call: %q", piece, got)
		}
	}
}

// Cancelling mid-action releases every key and button it held, promptly.
func TestCancelReleasesHeld(t *testing.T) {
	type action struct {
		name string
		run  func(ctx context.Context, h *Human, s *cdp.Session) error
	}
	actions := []action{
		{"type", func(ctx context.Context, h *Human, s *cdp.Session) error { return h.TypeText(ctx, s, "HELLO there") }},
		{"click", func(ctx context.Context, h *Human, s *cdp.Session) error {
			return h.Click(ctx, s, box(400, 400, 60, 30), ClickOpts{Mods: ModShift | ModMeta, Count: 2})
		}},
		{"chord", func(ctx context.Context, h *Human, s *cdp.Session) error {
			c, _ := ParseChord("Control+Shift+K", "linux")
			return h.Key(ctx, s, c, KeyPress)
		}},
		{"drag", func(ctx context.Context, h *Human, s *cdp.Session) error {
			_, err := h.Drag(ctx, s, box(100, 100, 40, 40), box(500, 300, 40, 40), 5)
			return err
		}},
	}
	for _, a := range actions {
		cancelled := 0
		cuts := []int{1, 2, 3, 4, 5, 6, 7, 9, 12, 16, 20, 25, 30, 40, 50, 60}
		for _, cut := range cuts {
			rg := newRig(t)
			h := rg.human(ModeCareful, uint64(cut), "linux")
			ctx, cancel := context.WithCancel(tctx(t))
			rg.clk.onSleep = func(n int) {
				if n == cut {
					cancel()
				}
			}
			err := a.run(ctx, h, rg.s)
			cancel()
			evs := rg.events()
			if err == nil {
				continue // finished before the cut
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s cut %d: %v", a.name, cut, err)
			}
			cancelled++
			balanced(t, evs)
			if b := h.base.state(rg.s).buttons; b != 0 {
				t.Fatalf("%s cut %d: buttons %d left down", a.name, cut, b)
			}
			downs := len(ofType(evs, "mousePressed"))
			if ups := len(ofType(evs, "mouseReleased")); ups != downs {
				t.Fatalf("%s cut %d: %d presses, %d releases", a.name, cut, downs, ups)
			}
		}
		if cancelled < 4 {
			t.Fatalf("%s: only %d runs were cut short", a.name, cancelled)
		}
	}
}

func scenario(t *testing.T, h *Human, s *cdp.Session) {
	t.Helper()
	ctx := WithCallOptions(tctx(t), CallOptions{Typos: true})
	steps := []func() error{
		func() error { return h.Click(ctx, s, box(500, 300, 120, 40), ClickOpts{}) },
		func() error { return h.TypeText(ctx, s, "Some text, typed. With Capitals!") },
		func() error { return h.Wheel(ctx, s, Point{640, 400}, 0, 1500) },
		func() error { c, _ := ParseChord("Control+A", "linux"); return h.Key(ctx, s, c, KeyPress) },
		func() error { return h.Move(ctx, s, Point{20, 20}, 0) },
		func() error {
			_, err := h.Drag(ctx, s, box(100, 500, 40, 40), box(800, 200, 40, 40), 5)
			return err
		},
	}
	for _, f := range steps {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSameSeedSameStream(t *testing.T) {
	run := func(seed uint64, m Mode) []ev {
		rg := newRig(t)
		scenario(t, rg.human(m, seed, "linux"), rg.s)
		return rg.events()
	}
	for _, m := range []Mode{ModeFast, ModeCareful} {
		a, b, c := run(1234, m), run(1234, m), run(1235, m)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%s: same seed, different streams", m)
		}
		if reflect.DeepEqual(a, c) {
			t.Fatalf("%s: different seeds, same stream", m)
		}
		monotonic(t, a)
		balanced(t, a)
	}
}

// Off sends what Plain sends.
func TestOffModeIsPlain(t *testing.T) {
	run := func(d Driver, rg *rig) []ev {
		ctx := tctx(t)
		if err := d.Click(ctx, rg.s, box(10, 10, 50, 20), ClickOpts{Count: 2}); err != nil {
			t.Fatal(err)
		}
		if err := d.TypeText(ctx, rg.s, "Hi ü!"); err != nil {
			t.Fatal(err)
		}
		if err := d.Wheel(ctx, rg.s, Point{100, 100}, 0, 300); err != nil {
			t.Fatal(err)
		}
		return rg.events()
	}
	r1, r2 := newRig(t), newRig(t)
	a := run(&Plain{Platform: "linux"}, r1)
	b := run(r2.human(ModeOff, 1, "linux"), r2)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("off differs from plain:\n%v\n%v", a, b)
	}
	// A per-call override turns a careful driver off for one call.
	r3 := newRig(t)
	h := r3.human(ModeCareful, 1, "linux")
	ctx := WithCallOptions(tctx(t), CallOptions{Mode: ModeOff})
	if err := h.Click(ctx, r3.s, box(700, 500, 50, 20), ClickOpts{}); err != nil {
		t.Fatal(err)
	}
	if n := len(ofType(r3.events(), "mouseMoved")); n != 1 {
		t.Fatalf("off override sent %d moves", n)
	}
	if h.Budget(ctx) != (Budget{}) {
		t.Fatal("off budget")
	}
}

func TestWheelPlans(t *testing.T) {
	for _, plat := range []Platform{"linux", "darwin"} {
		for _, m := range []Mode{ModeFast, ModeCareful} {
			p := profileFor(m, 1)
			for seed := range uint64(100) {
				plan := planWheel(NewRNG(seed), p, plat.Mac(), 0, 1500)
				var sum float64
				var peak, maxD float64
				peakAt := 0
				for i, st := range plan {
					sum += st.DY
					if st.DX != 0 {
						t.Fatalf("sideways delta %v", st)
					}
					if i > 0 && st.T-plan[i-1].T < p.frameMin {
						t.Fatalf("events %v apart", st.T-plan[i-1].T)
					}
					if st.DY > peak {
						peak, peakAt = st.DY, i
					}
					maxD = math.Max(maxD, math.Abs(st.DY))
				}
				if math.Abs(sum-1500) > 1e-6 {
					t.Fatalf("%s %s: total %v", plat, m, sum)
				}
				if plan[len(plan)-1].T > wheelCap(p) {
					t.Fatalf("%s %s: gesture %v", plat, m, plan[len(plan)-1].T)
				}
				if len(plan) < 6 {
					t.Fatalf("%s %s: %d events", plat, m, len(plan))
				}
				if plat.Mac() {
					// A fast flick reports large deltas at its peak.
					if maxD > 150 {
						t.Fatalf("trackpad delta %v", maxD)
					}
					// Momentum: the deltas decay after the peak.
					tail := plan[len(plan)-1].DY
					if tail > 0 && (peakAt > len(plan)/2 || tail > peak/3) {
						t.Fatalf("no decay: peak %v at %d, tail %v", peak, peakAt, tail)
					}
				} else if math.Abs(plan[0].DY-100) > 10 {
					t.Fatalf("notch %v", plan[0].DY)
				}
			}
		}
	}
	// A huge scroll stays within the gesture budget.
	p := profileFor(ModeFast, 1)
	plan := planWheel(NewRNG(1), p, false, 0, 100_000)
	if len(plan) > p.wheelEventsMax || plan[len(plan)-1].T > wheelCap(p) {
		t.Fatalf("huge scroll: %d events, %v", len(plan), plan[len(plan)-1].T)
	}
	// Overshoot happens about as often as configured in careful mode.
	pc := profileFor(ModeCareful, 1)
	overs := 0
	for seed := range uint64(1000) {
		for _, st := range planWheel(NewRNG(seed), pc, false, 0, 1500) {
			if st.DY < 0 {
				overs++
				break
			}
		}
	}
	if rate := float64(overs) / 1000; math.Abs(rate-pc.scrollOvershootP) > 0.05 {
		t.Fatalf("overshoot rate %v", rate)
	}
}

func TestHumanWheelAtCursor(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 3, "linux")
	ctx := tctx(t)
	if err := h.Wheel(ctx, rg.s, Point{640, 360}, 0, -900); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	monotonic(t, evs)
	wheels := ofType(evs, "mouseWheel")
	if len(wheels) < 5 {
		t.Fatalf("one jump: %v", wheels)
	}
	var sum float64
	for _, w := range wheels {
		if w.X != 640 || w.Y != 360 {
			t.Fatalf("wheel away from the cursor: %v", w)
		}
		sum += w.DeltaY
	}
	if math.Abs(sum+900) > 1e-6 {
		t.Fatalf("total %v", sum)
	}
	if moves := ofType(evs, "mouseMoved"); len(moves) == 0 || moves[len(moves)-1].X != 640 {
		t.Fatal("no move to the wheel's point")
	}
}

// Every action fits its budget over many seeds, and a deadline compresses
// it further.
func TestBudgetsHold(t *testing.T) {
	for _, m := range []Mode{ModeFast, ModeCareful} {
		b := m.Budget()
		for seed := range uint64(40) {
			rg := newRig(t)
			h := rg.human(m, seed, "linux")
			ctx := WithCallOptions(tctx(t), CallOptions{Typos: true})
			h.SetPosition(rg.s, Point{5, 5})
			measure := func(name string, budget time.Duration, f func() error) {
				t0 := rg.clk.Now()
				if err := f(); err != nil {
					t.Fatal(err)
				}
				if took := rg.clk.Now().Sub(t0); took > budget {
					t.Fatalf("%s %s seed %d: %v over budget %v", m, name, seed, took, budget)
				}
			}
			measure("click", b.Click(2, ModCtrl), func() error {
				return h.Click(ctx, rg.s, box(1500, 1000, 10, 10), ClickOpts{Count: 2, Mods: ModCtrl})
			})
			text := "A longer sentence, with punctuation; and CAPS."
			measure("type", b.Type(len(text), false), func() error { return h.TypeText(ctx, rg.s, text) })
			measure("scroll", b.Scroll(), func() error { return h.Wheel(ctx, rg.s, Point{10, 10}, 0, 5000) })
			c, _ := ParseChord("Control+Shift+K", "linux")
			measure("chord", b.Chord(c.Mods), func() error { return h.Key(ctx, rg.s, c, KeyPress) })
		}
	}
	// A context deadline shorter than the plan compresses it.
	rg := newRig(t)
	h := rg.human(ModeCareful, 1, "linux")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t0 := rg.clk.Now()
	if err := h.TypeText(ctx, rg.s, strings.Repeat("slow typing ", 10)); err != nil {
		t.Fatal(err)
	}
	if took := rg.clk.Now().Sub(t0); took > time.Second {
		t.Fatalf("deadline ignored: %v", took)
	}
}

// Typing rhythm: alternating hands is quicker than one finger on two keys,
// and the inter-key pauses spread over their range.
func TestTypingRhythm(t *testing.T) {
	p := profileFor(ModeFast, 1)
	gap := func(text string) time.Duration {
		var sum time.Duration
		n := 0
		for seed := range uint64(300) {
			plan := planType(NewRNG(seed), p, text, false, false)
			sum += plan[1].wait
			n++
		}
		return sum / time.Duration(n)
	}
	alt, same := gap("fj"), gap("ft") // f-j: two hands; f-t: one index finger
	if alt >= same {
		t.Fatalf("alternating %v, same finger %v", alt, same)
	}
	var lo, hi int
	r := NewRNG(9)
	for range 2000 {
		w := planType(r, p, "ab", false, false)[1].wait
		if w < (p.keyGapMin+p.keyGapMax)/2 {
			lo++
		} else {
			hi++
		}
	}
	if lo < 600 || hi < 600 {
		t.Fatalf("gaps lopsided: %d below the middle, %d above", lo, hi)
	}
}

// On macOS the browser gets no native key code (a Windows code there
// stalls later mouse input); elsewhere it gets the Windows code.
func TestNativeKeyCode(t *testing.T) {
	sh, _ := LookupKey("Shift")
	p := (&Plain{}).keyParams(Chord{Mods: ModShift, Key: sh}, true)
	want := int64(16)
	if HostPlatform == "darwin" {
		want = 0
	}
	if p.NativeVirtualKeyCode != want || p.WindowsVirtualKeyCode != 16 {
		t.Fatalf("native %d windows %d", p.NativeVirtualKeyCode, p.WindowsVirtualKeyCode)
	}
}

// A deadline that compresses a move drops points rather than sending a
// burst: moves stay a mouse report apart.
func TestDeadlineDropsPoints(t *testing.T) {
	full := newRig(t)
	h := full.human(ModeCareful, 3, "linux")
	h.SetPosition(full.s, Point{10, 10})
	if err := h.Move(tctx(t), full.s, Point{1500, 900}, 0); err != nil {
		t.Fatal(err)
	}
	n := len(full.events())

	rg := newRig(t)
	h = rg.human(ModeCareful, 3, "linux")
	h.SetPosition(rg.s, Point{10, 10})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := h.Move(ctx, rg.s, Point{1500, 900}, 0); err != nil {
		t.Fatal(err)
	}
	moves := ofType(rg.events(), "mouseMoved")
	if len(moves) >= n || len(moves) < 2 {
		t.Fatalf("%d moves compressed, %d in full", len(moves), n)
	}
	for i := 1; i < len(moves)-1; i++ {
		if moves[i].T-moves[i-1].T < minFrame {
			t.Fatalf("moves %v apart", moves[i].T-moves[i-1].T)
		}
	}
	if last := moves[len(moves)-1]; last.X != 1500 || last.Y != 900 {
		t.Fatalf("ends at %v", last)
	}
}

// No print verb shows what a plan types.
func TestPlansPrintNoText(t *testing.T) {
	const secret = "Zq9!secretXY"
	p := profileFor(ModeCareful, 1)
	plan := planType(NewRNG(1), p, secret, false, true)
	us := withTypos(NewRNG(2), units(secret+" ü日本"), 1)
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		for _, v := range []any{plan, plan[0], us, us[0]} {
			if out := fmt.Sprintf(f, v); strings.ContainsAny(out, "Zq9!XYü日本") || strings.Contains(out, "secret") {
				t.Fatalf("%s prints %s", f, out)
			}
		}
	}
}

// A tab's random stream comes from its key, not from which tab was used
// first.
func TestTabStreamsByKey(t *testing.T) {
	rg := newRig(t)
	s2, err := rg.fake.Attach(tctx(t), rg.conn, "", "S2", "page")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[*cdp.Session]string{rg.s: "t1", s2: "t2"}
	stream := func(order ...*cdp.Session) []ev {
		rg.reset()
		h := NewHuman(HumanOptions{Mode: ModeFast, Seed: 5, Platform: "linux", Clock: rg.clk,
			TabKey: func(s *cdp.Session) string { return keys[s] }})
		for _, s := range order {
			h.tab(tctx(t), s)
		}
		if err := h.Click(tctx(t), s2, box(300, 300, 50, 20), ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		evs := rg.events()
		t0 := evs[0].T
		for i := range evs {
			evs[i].T -= t0
		}
		return evs
	}
	a, b := stream(rg.s, s2), stream(s2, rg.s)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("tab t2's input depends on which tab was used first")
	}
}

// A press or a wheel turn right after a key event waits a human moment.
func TestPauseAfterKey(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 6, "linux")
	ctx := tctx(t)
	at := h.Position(rg.s)
	if at == (Point{}) {
		h.tab(ctx, rg.s)
		at = h.Position(rg.s)
	}
	c, _ := ParseChord("Shift", "linux")
	p := profileFor(ModeFast, 1)
	check := func(name string, f func() error, typ string) {
		rg.reset()
		if err := h.Key(ctx, rg.s, c, KeyPress); err != nil {
			t.Fatal(err)
		}
		if err := f(); err != nil {
			t.Fatal(err)
		}
		evs := rg.events()
		var keyUp, next time.Duration = -1, -1
		for _, e := range evs {
			if e.Type == "keyUp" {
				keyUp = e.T
			}
			if e.Type == typ && next < 0 {
				next = e.T
			}
		}
		if next-keyUp < p.leadMin {
			t.Fatalf("%s %v after the key", name, next-keyUp)
		}
	}
	check("press", func() error { return h.Down(ctx, rg.s, at, Left, 0, 1) }, "mousePressed")
	if err := h.Up(ctx, rg.s, at, Left, 0, 1); err != nil {
		t.Fatal(err)
	}
	check("wheel", func() error { return h.Wheel(ctx, rg.s, at, 0, 100) }, "mouseWheel")
}

// A viewport read long ago is read again when a path would leave it.
func TestViewportRefresh(t *testing.T) {
	rg := newRig(t)
	reads := 0
	rg.fake.Handle("Page.getLayoutMetrics", func(cdptest.Request) (any, error) {
		reads++
		w, h := 800, 600
		if reads > 1 {
			w, h = 1600, 1200
		}
		return map[string]any{"cssLayoutViewport": map[string]any{"clientWidth": w, "clientHeight": h}}, nil
	})
	h := rg.human(ModeFast, 1, "linux")
	ctx := tctx(t)
	if err := h.Move(ctx, rg.s, Point{400, 300}, 0); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("%d reads", reads)
	}
	if err := h.Move(ctx, rg.s, Point{500, 300}, 0); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("read again for a path inside the viewport: %d", reads)
	}
	_ = rg.clk.Sleep(ctx, 3*time.Second)
	if err := h.Move(ctx, rg.s, Point{1500, 1100}, 0); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("%d reads after the window grew", reads)
	}
	tb := h.tab(ctx, rg.s)
	if b := h.bounds(ctx, rg.s, tb); b.maxX != 1599 || b.maxY != 1199 {
		t.Fatalf("bounds %+v", b)
	}
}

// Every mouse event carries a real mouse's pressure: 0.5 while a button is
// down after it (presses, moves while dragging, the release of one of two
// buttons), 0 otherwise (plain moves, the last release, wheel turns), in
// every mode.
func TestMousePressure(t *testing.T) {
	drivers := []struct {
		name string
		drv  func(rg *rig) Driver
	}{
		{"plain", func(*rig) Driver { return &Plain{Platform: "linux"} }},
		{"off", func(rg *rig) Driver { return rg.human(ModeOff, 1, "linux") }},
		{"fast", func(rg *rig) Driver { return rg.human(ModeFast, 1, "linux") }},
		{"careful", func(rg *rig) Driver { return rg.human(ModeCareful, 1, "linux") }},
	}
	for _, dc := range drivers {
		t.Run(dc.name, func(t *testing.T) {
			rg := newRig(t)
			d := dc.drv(rg)
			ctx := tctx(t)
			steps := []func() error{
				func() error { return d.Click(ctx, rg.s, box(100, 100, 60, 30), ClickOpts{Count: 2}) },
				func() error {
					_, err := d.Drag(ctx, rg.s, box(200, 200, 40, 40), box(500, 300, 40, 40), 6)
					return err
				},
				func() error { return d.Down(ctx, rg.s, Point{300, 300}, Left, 0, 1) },
				func() error { return d.Move(ctx, rg.s, Point{350, 320}, 0) },
				func() error { return d.Down(ctx, rg.s, Point{350, 320}, Right, 0, 1) },
				func() error { return d.Up(ctx, rg.s, Point{350, 320}, Right, 0, 1) },
				func() error { return d.Move(ctx, rg.s, Point{380, 330}, 0) },
				func() error { return d.Up(ctx, rg.s, Point{380, 330}, Left, 0, 1) },
				func() error { return d.Move(ctx, rg.s, Point{50, 60}, 0) },
				func() error { return d.Wheel(ctx, rg.s, Point{50, 60}, 0, 300) },
			}
			for _, f := range steps {
				if err := f(); err != nil {
					t.Fatal(err)
				}
			}
			seen := map[string]int{}
			for _, e := range rg.events() {
				if e.Method != "Input.dispatchMouseEvent" {
					continue
				}
				want := 0.0
				if e.Buttons != 0 && e.Type != "mouseWheel" {
					want = 0.5
				}
				if e.Force != want {
					t.Fatalf("%v: force %v, want %v", e, e.Force, want)
				}
				if e.Type == "mousePressed" && e.Force != 0.5 {
					t.Fatalf("press without pressure: %v", e)
				}
				key := e.Type
				if e.Force != 0 {
					key += "/held"
				}
				seen[key]++
			}
			for _, k := range []string{"mousePressed/held", "mouseMoved/held", "mouseMoved", "mouseReleased", "mouseReleased/held", "mouseWheel"} {
				if seen[k] == 0 {
					t.Errorf("no %s event: %v", k, seen)
				}
			}
		})
	}
}
