package page

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
)

// ScrollOptions are the parameters of Scroll.
type ScrollOptions struct {
	Common
	// Locator, if set, is the element to scroll into view (IntoView) or
	// the scroll container to scroll; else the page scrolls.
	Locator
	// Direction is down (default), up, left or right.
	Direction string
	// Amount is pixels; 0 means one page (85% of the viewport).
	Amount int
	// To is "top" or "bottom": scroll all the way.
	To string
	// IntoView scrolls the target into view instead of scrolling by an amount.
	IntoView bool
}

type scrollState struct {
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	MaxX float64 `json:"maxX"`
	MaxY float64 `json:"maxY"`
}

// pageScrollState reads the page's scroll state: jsScrollState on the
// document's scrolling element.
const jsPageScrollState = `function(){var e=document.scrollingElement||document.documentElement;
return {x:e.scrollLeft,y:e.scrollTop,maxX:Math.max(0,e.scrollWidth-e.clientWidth),maxY:Math.max(0,e.scrollHeight-e.clientHeight)}}`

// Scroll scrolls the page or a container with trusted mouse-wheel events,
// or scrolls an element into view. The result says whether the end was
// reached (at_end), so agents know when to stop.
func (p *Page) Scroll(ctx context.Context, o ScrollOptions) *action.Result {
	return p.job(ctx, "scroll", o.Common, func(ctx context.Context, r *action.Result) error {
		dir := strings.ToLower(o.Direction)
		to := strings.ToLower(o.To)
		switch to {
		case "":
		case "top":
			dir = "up"
		case "bottom":
			dir = "down"
		default:
			return action.InvalidArgs("scroll", "to", "must be top or bottom", "bottom")
		}
		if dir == "" {
			dir = "down"
		}
		if dir != "down" && dir != "up" && dir != "left" && dir != "right" {
			return action.InvalidArgs("scroll", "direction", "must be up, down, left or right", "down")
		}
		if o.Amount < 0 {
			return action.InvalidArgs("scroll", "amount", "is negative", "pixels, or 0 for one page")
		}
		hasTarget := strings.TrimSpace(o.Target) != ""
		if o.IntoView {
			if !hasTarget {
				return action.InvalidArgs("scroll", "target", "is required with into_view", "a ref such as @e12")
			}
			sp, err := o.spec()
			if err != nil {
				return err
			}
			rd, err := p.actionable(ctx, sp, actOpts{timeout: o.timeout(defaultActionTimeout), force: true})
			if err != nil {
				return err
			}
			p.noteHandle(ctx, r, rd.h)
			return nil
		}
		vw, vh := p.viewport(ctx)
		at := input.Point{X: vw / 2, Y: vh / 2}
		read := func() (scrollState, error) {
			var st scrollState
			err := p.o.Worlds.CallValue(ctx, p.s, "", jsPageScrollState, nil, &st)
			return st, err
		}
		var h *handle
		if hasTarget {
			sp, err := o.spec()
			if err != nil {
				return err
			}
			rd, err := p.actionable(ctx, sp, actOpts{timeout: o.timeout(defaultActionTimeout), hit: true})
			if err != nil {
				return err
			}
			h = rd.h
			p.noteHandle(ctx, r, h)
			at = rd.point
			read = func() (scrollState, error) {
				var st scrollState
				err := p.callOn(ctx, h.sess, h.obj, jsScrollState, nil, &st)
				return st, err
			}
		}
		before, err := read()
		if err != nil {
			return err
		}
		amount := float64(o.Amount)
		if amount == 0 {
			if dir == "left" || dir == "right" {
				amount = math.Round(vw * 0.85)
			} else {
				amount = math.Round(vh * 0.85)
			}
		}
		if to != "" {
			amount = math.Max(before.MaxY, before.MaxX) + vh
		}
		var dx, dy float64
		switch dir {
		case "down":
			dy = amount
		case "up":
			dy = -amount
		case "right":
			dx = amount
		case "left":
			dx = -amount
		}
		// A notched wheel turns whole notches, and one gesture only so
		// many: what the wheel really asks the page for is reported, and is
		// what the page is expected to move.
		wdx, wdy := dx, dy
		if h := p.human(); h != nil {
			wdx, wdy = h.WheelDistance(ctx, dx, dy)
		}
		if err := p.fieldLock(ctx, nil, lockWheel); err != nil {
			return err
		}
		if err := p.drv.Move(ctx, p.s, at, 0); err != nil {
			return err
		}
		if err := p.drv.Wheel(ctx, p.s, at, dx, dy); err != nil {
			return err
		}
		// Whether the page can move that way at all: a busy browser may
		// apply the wheel late, so a scroll that should happen is waited
		// for longer than one that cannot.
		expect := math.Hypot(wdx, wdy) >= 1
		switch dir {
		case "down":
			expect = expect && before.Y < before.MaxY-1
		case "up":
			expect = expect && before.Y > 0
		case "right":
			expect = expect && before.X < before.MaxX-1
		case "left":
			expect = expect && before.X > 0
		}
		after, err := p.waitScroll(ctx, read, before, expect, o.timeout(defaultActionTimeout))
		if err != nil {
			return err
		}
		moved := math.Hypot(after.X-before.X, after.Y-before.Y)
		atEnd := false
		switch dir {
		case "down":
			atEnd = after.Y >= after.MaxY-1
		case "up":
			atEnd = after.Y <= 0
		case "right":
			atEnd = after.X >= after.MaxX-1
		case "left":
			atEnd = after.X <= 0
		}
		r.Set("scrolled", math.Round(moved))
		r.Set("at_end", atEnd)
		if wdx != dx || wdy != dy {
			asked := math.Round(math.Hypot(dx, dy))
			wheel := math.Round(math.Hypot(wdx, wdy))
			r.Set("wheel", wheel)
			if !atEnd && wheel < asked {
				r.AddNotice("scroll_partial", fmt.Sprintf("one wheel gesture turns at most %g px (whole notches); %g px were asked. Scroll again to go further.", wheel, asked), nil)
			}
		}
		r.Set("position", map[string]any{"x": math.Round(after.X), "y": math.Round(after.Y),
			"max_x": math.Round(after.MaxX), "max_y": math.Round(after.MaxY)})
		if moved < 1 {
			what := "the page"
			if h != nil {
				what = h.desc()
			}
			if atEnd {
				r.AddNotice("scroll_at_end", fmt.Sprintf("%s is already scrolled to the %s", what, endWord(dir)), nil)
			} else {
				r.AddNotice("scroll_no_effect", what+" did not scroll; the pointer may be over a different scroll container",
					map[string]any{"hint": "Pass the scroll container's ref as target."})
			}
		}
		return nil
	})
}

func endWord(dir string) string {
	switch dir {
	case "up":
		return "top"
	case "left":
		return "left edge"
	case "right":
		return "right edge"
	}
	return "bottom"
}

// scrollIdleWait is how long a scroll that cannot move anything is watched.
const scrollIdleWait = 300 * time.Millisecond

// waitScroll waits until the scroll position stops changing (smooth
// scrolling animates over several frames). When the page was expected to
// move it waits up to the action's timeout for the movement to start: a
// busy machine applies wheel events late.
func (p *Page) waitScroll(ctx context.Context, read func() (scrollState, error), before scrollState, expect bool, timeout time.Duration) (scrollState, error) {
	wait := scrollIdleWait
	if expect {
		wait = timeout
	}
	deadline := time.Now().Add(wait)
	last := before
	stableReads := 0
	for {
		if !sleep(ctx, 40*time.Millisecond) {
			return last, ctx.Err()
		}
		cur, err := read()
		if err != nil {
			return last, err
		}
		if cur == last {
			stableReads++
		} else {
			stableReads = 0
		}
		last = cur
		moved := cur != before
		if (moved && stableReads >= 4) || (!moved && !expect && stableReads >= 4) || time.Now().After(deadline) {
			return cur, nil
		}
	}
}

// DragOptions are the parameters of Drag.
type DragOptions struct {
	Common
	From Locator
	To   Locator
	// Steps is the number of pointer moves between the points (default 12).
	Steps int
}

// Drag drags one element onto another with trusted pointer events. Pages
// that use HTML drag and drop get real drag events with their own data.
func (p *Page) Drag(ctx context.Context, o DragOptions) *action.Result {
	return p.job(ctx, "drag", o.Common, func(ctx context.Context, r *action.Result) error {
		from, err := o.From.spec()
		if err != nil {
			return err
		}
		to, err := o.To.spec()
		if err != nil {
			return err
		}
		t := o.timeout(defaultActionTimeout)
		src, err := p.actionable(ctx, from, actOpts{timeout: t, hit: true, enabled: true})
		if err != nil {
			return err
		}
		// The drop target only has to be visible: whatever is dragged may
		// cover it.
		dst, err := p.actionable(ctx, to, actOpts{timeout: t, force: true})
		if err != nil {
			return err
		}
		// Scrolling the drop target into view may have moved the source.
		if src, err = p.actionable(ctx, from, actOpts{timeout: t, hit: true, enabled: true}); err != nil {
			return err
		}
		if err := p.dragGuard(ctx, src.h); err != nil {
			return err
		}
		if err := p.dropLock(ctx, src.h, input.Point{}); err != nil {
			return err
		}
		steps := o.Steps
		if steps <= 0 {
			steps = 12
		}
		res, err := p.drv.Drag(ctx, p.s, input.Target{Quad: src.quad, Point: src.point}, input.Target{Quad: dst.quad, Point: dst.quad.Center()}, steps)
		if err != nil {
			return err
		}
		r.Set("from", src.h.desc())
		r.Set("to", dst.h.desc())
		r.Set("html5", res.HTML5)
		return nil
	})
}

// MouseOptions are the parameters of Mouse: raw pointer input at viewport
// coordinates, for canvases and widgets without elements to target.
type MouseOptions struct {
	Common
	// Action is move, click (default), down, up or wheel.
	Action string
	X, Y   float64
	Button string
	Count  int
	DeltaX float64
	DeltaY float64
}

// Mouse sends raw pointer input at viewport coordinates.
func (p *Page) Mouse(ctx context.Context, o MouseOptions) *action.Result {
	return p.job(ctx, "mouse", o.Common, func(ctx context.Context, r *action.Result) error {
		vw, vh := p.viewport(ctx)
		if o.X < 0 || o.Y < 0 || o.X >= vw || o.Y >= vh {
			return action.InvalidArgs("mouse", "x/y", fmt.Sprintf("(%g,%g) is outside the %gx%g viewport", o.X, o.Y, vw, vh),
				"coordinates inside the viewport")
		}
		at := input.Point{X: o.X, Y: o.Y}
		btn := input.Button(strings.ToLower(o.Button))
		if btn == "" {
			btn = input.Left
		}
		if btn != input.Left && btn != input.Right && btn != input.Middle {
			return action.InvalidArgs("mouse", "button", "must be left, right or middle", "left")
		}
		count := max(o.Count, 1)
		if a := strings.ToLower(o.Action); a == "" || a == "click" || a == "down" {
			if err := p.middlePaste(ctx, btn); err != nil {
				return err
			}
			// A press on a locked number field would step its value (see fieldlock.go).
			if err := p.pressLock(ctx, at); err != nil {
				return err
			}
		}
		if strings.EqualFold(o.Action, "down") {
			// A press on selected text starts dragging it.
			if err := p.dragGuard(ctx, nil); err != nil {
				return err
			}
			if err := p.dropLock(ctx, nil, at); err != nil {
				return err
			}
		}
		if strings.EqualFold(o.Action, "wheel") {
			if err := p.fieldLock(ctx, nil, lockWheel); err != nil {
				return err
			}
		}
		switch strings.ToLower(o.Action) {
		case "", "click":
			var q input.Quad
			q = input.Quad{at.X, at.Y, at.X + 1, at.Y, at.X + 1, at.Y + 1, at.X, at.Y + 1}
			return p.drv.Click(exact(ctx), p.s, input.Target{Quad: q, Point: at}, input.ClickOpts{Button: btn, Count: count})
		case "move":
			return p.drv.Move(ctx, p.s, at, 0)
		case "down":
			return p.drv.Down(ctx, p.s, at, btn, 0, count)
		case "up":
			return p.drv.Up(ctx, p.s, at, btn, 0, count)
		case "wheel":
			if h := p.human(); h != nil {
				wx, wy := h.WheelDistance(ctx, o.DeltaX, o.DeltaY)
				r.Set("wheel", map[string]any{"dx": wx, "dy": wy})
			}
			return p.drv.Wheel(ctx, p.s, at, o.DeltaX, o.DeltaY)
		}
		return action.InvalidArgs("mouse", "action", "must be move, click, down, up or wheel", "click")
	})
}
