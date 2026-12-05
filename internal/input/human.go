package input

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// HumanOptions configures a Human driver.
type HumanOptions struct {
	// Mode is the default mode; a call can override it (WithCallOptions).
	// Empty means DefaultMode.
	Mode Mode
	// Seed makes the input reproducible: the same seed and the same calls
	// in the same order give the same events with the same timings.
	// Sessions should derive it from something stable per session.
	Seed uint64
	// Platform picks keyboard conventions and the wheel model (notched
	// wheel, or macOS trackpad deltas). Empty means HostPlatform.
	Platform Platform
	// Speed multiplies every human pause (1.2 is 20% slower); 0 means 1.
	// It is clamped to [0.5, 2].
	Speed float64
	// Clock tells time and waits; nil means RealClock.
	Clock Clock
	// TabKey names a tab stably (the session's tab label, such as "t1");
	// each tab's random stream is derived from Seed and this key, so it
	// does not depend on which tab was used first. Nil means the target
	// id, which is stable for a tab's life but differs between runs: pass
	// a key for runs that must repeat exactly.
	TabKey func(s *cdp.Session) string
}

// Human is a Driver whose input looks like a person's: the pointer has a
// position per tab and travels from it along curved paths, hovers before
// pressing, holds buttons and keys for a human time, types with a typist's
// rhythm and scrolls the wheel in a gesture. ModeOff sends exactly what
// Plain sends.
//
// Every wait ends as soon as the call's context does, and a key or button
// that was down is then released. Every action fits its mode's Budget and
// is compressed further to fit a context deadline.
type Human struct {
	o    HumanOptions
	base *Plain

	mu   sync.Mutex
	tabs map[string]*tab
}

// tab is the per-tab state of a Human driver. The cursor position and the
// buttons held live in the shared Plain state so plain sends move the same
// cursor.
type tab struct {
	init sync.Once

	mu        sync.Mutex
	rng       *RNG
	vw, vh    float64   // viewport, 0 when unknown
	vpRead    time.Time // when the viewport was last read
	lastInput time.Time // the last event sent
	lastMove  time.Time // the pointer arrived where it is
	lastPress time.Time
}

// NewHuman returns a humanized driver.
func NewHuman(o HumanOptions) *Human {
	o.Mode = o.Mode.resolve()
	o.Speed = clampSpeed(o.Speed)
	if o.Platform == "" {
		o.Platform = HostPlatform
	}
	if o.Clock == nil {
		o.Clock = RealClock
	}
	return &Human{o: o, base: &Plain{Platform: o.Platform}, tabs: map[string]*tab{}}
}

var _ Driver = (*Human)(nil)

// Mode returns the driver's default mode.
func (h *Human) Mode() Mode { return h.o.Mode }

// Position returns where the pointer is in the tab of s.
func (h *Human) Position(s *cdp.Session) Point { return h.base.Position(s) }

// SetPosition records that the pointer is at p in the tab of s without
// sending anything: a person moved it (takeover), or the caller knows
// better. The next move starts from there.
func (h *Human) SetPosition(s *cdp.Session, p Point) {
	h.tab(context.Background(), s)
	h.base.setState(s, func(ps *pointerState) { ps.at = p })
}

// Budget returns the time budget of an action made with ctx (its mode,
// at the driver's speed).
func (h *Human) Budget(ctx context.Context) Budget {
	_, p := h.call(ctx)
	return budgetOf(p)
}

// ClickPoint picks a point anywhere in the inner part of t (15% margins
// left out, the viewport respected), spread like a person's aim at the
// whole element. Click itself only aims within a few pixels of the point
// the caller passed, since that is the point the caller checked; a caller
// that wants the wider spread picks a point here, checks what is under
// it, and clicks it with CallOptions.Exact.
func (h *Human) ClickPoint(ctx context.Context, s *cdp.Session, t Target) Point {
	tb := h.tab(ctx, s)
	b := h.bounds(ctx, s, tb, t.Point)
	var p Point
	tb.draw(func(r *RNG) { p = spreadPoint(r, t, CallOptionsFrom(ctx).Exact, b) })
	return p
}

// call returns the options and the timing profile of a call.
func (h *Human) call(ctx context.Context) (CallOptions, profile) {
	co := CallOptionsFrom(ctx)
	m := h.o.Mode
	if co.Mode != "" {
		m = co.Mode.resolve()
	}
	return co, profileFor(m, h.o.Speed)
}

func (h *Human) clock() Clock { return h.o.Clock }

// tab returns the state of the tab of s, creating it on first use: its own
// random stream, its viewport, and a starting pointer position in the
// upper middle of the viewport (where a person's pointer rests after
// opening a page) unless the pointer already moved.
func (h *Human) tab(ctx context.Context, s *cdp.Session) *tab {
	key := string(s.ID())
	h.mu.Lock()
	tb, ok := h.tabs[key]
	if !ok {
		name := string(s.TargetID())
		if h.o.TabKey != nil {
			name = h.o.TabKey(s)
		}
		tb = &tab{rng: NewRNG(MixSeed(h.o.Seed, "tab:"+name))}
		h.tabs[key] = tb
	}
	h.mu.Unlock()
	tb.init.Do(func() {
		vw, vh := viewport(ctx, s)
		tb.vw, tb.vh, tb.vpRead = vw, vh, h.clock().Now()
		if h.base.state(s).at != (Point{}) {
			return
		}
		w, hh := tb.vw, tb.vh
		if w == 0 || hh == 0 {
			w, hh = 1280, 720
		}
		tb.mu.Lock()
		start := Point{math.Round(w * tb.rng.Uniform(0.3, 0.7)), math.Round(hh * tb.rng.Uniform(0.12, 0.35))}
		tb.mu.Unlock()
		h.base.setState(s, func(ps *pointerState) { ps.at = start })
	})
	return tb
}

// Forget drops the state of a tab that closed.
func (h *Human) Forget(s *cdp.Session) {
	h.mu.Lock()
	delete(h.tabs, string(s.ID()))
	h.mu.Unlock()
	h.base.mu.Lock()
	delete(h.base.pointer, string(s.ID()))
	h.base.mu.Unlock()
}

// viewport asks the browser for the layout viewport size; 0, 0 when it
// cannot tell. It only bounds pointer paths and places the first pointer
// position, so a failure costs nothing but realism.
func viewport(ctx context.Context, s *cdp.Session) (float64, float64) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var m struct {
		CSSLayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"cssLayoutViewport"`
	}
	if err := s.Call(ctx, "Page.getLayoutMetrics", nil, &m); err != nil {
		return 0, 0
	}
	return m.CSSLayoutViewport.ClientWidth, m.CSSLayoutViewport.ClientHeight
}

// viewportStale is how long a viewport read is trusted before a path that
// would leave it makes us read it again (the window may have been
// resized).
const viewportStale = 2 * time.Second

// bounds returns the area pointer paths stay in: the viewport. It reads
// the viewport again when it is unknown, or when one of pts lies outside
// it and the last read is not fresh, so a resized window does not clamp
// paths to a stale size. Reading costs one call, made only then.
func (h *Human) bounds(ctx context.Context, s *cdp.Session, tb *tab, pts ...Point) rect {
	tb.mu.Lock()
	vw, vh, read := tb.vw, tb.vh, tb.vpRead
	tb.mu.Unlock()
	stale := vw <= 0 || vh <= 0
	if !stale && h.clock().Now().Sub(read) >= viewportStale {
		for _, p := range pts {
			if p.X < 0 || p.Y < 0 || p.X > vw-1 || p.Y > vh-1 {
				stale = true
			}
		}
	}
	if stale {
		if w, hh := viewport(ctx, s); w > 0 && hh > 0 {
			vw, vh = w, hh
			now := h.clock().Now()
			tb.mark(func(tb *tab) { tb.vw, tb.vh, tb.vpRead = w, hh, now })
		}
	}
	b := rect{0, 0, math.Inf(1), math.Inf(1)}
	if vw > 0 && vh > 0 {
		b.maxX, b.maxY = vw-1, vh-1
	}
	return b
}

// draw runs f with the tab's random stream.
func (tb *tab) draw(f func(r *RNG)) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	f(tb.rng)
}

func (tb *tab) mark(f func(tb *tab)) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	f(tb)
}

func (tb *tab) times() (lastInput, lastMove, lastPress time.Time) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.lastInput, tb.lastMove, tb.lastPress
}

// runner plays a planned timeline: offsets from its start, multiplied by
// scale (below 1 when a deadline compresses the plan). Waiting for an
// absolute offset rather than a gap keeps the total bounded however long
// the browser takes to answer each event.
type runner struct {
	clk   Clock
	ctx   context.Context
	start time.Time
	scale float64
}

func (h *Human) newRunner(ctx context.Context, planned time.Duration) *runner {
	return &runner{clk: h.clock(), ctx: ctx, start: h.clock().Now(), scale: deadlineScale(ctx, planned)}
}

// at waits until offset t of the plan.
func (r *runner) at(t time.Duration) error {
	target := r.start.Add(time.Duration(float64(t) * r.scale))
	return r.clk.Sleep(r.ctx, target.Sub(r.clk.Now()))
}

// deadlineScale is how much to compress a plan of length planned so it
// takes at most half of the time left before ctx's deadline: the rest is
// for the browser's answers and whatever the action does afterwards.
func deadlineScale(ctx context.Context, planned time.Duration) float64 {
	dl, ok := ctx.Deadline()
	if !ok || planned <= 0 {
		return 1
	}
	allow := time.Until(dl) / 2
	switch {
	case allow <= 0:
		return 0
	case planned <= allow:
		return 1
	}
	return float64(allow) / float64(planned)
}

// releaseKeys lets go of keys still down, last first, each on its own live
// context: a key left down after an interrupted call would stay held for
// all later input.
func (h *Human) releaseKeys(ctx context.Context, s *cdp.Session, down []Chord) {
	for i := len(down) - 1; i >= 0; i-- {
		rctx, cancel := releaseCtx(ctx)
		_ = h.sendKey(rctx, s, down[i], false)
		cancel()
	}
}
