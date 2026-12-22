package page

import (
	"context"
	"fmt"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
)

// Locator names the element an action works on.
type Locator struct {
	// Target is a ref ("@e12") or a selector: css=…, xpath=…, text=…,
	// role=button[name="Save"], a bare XPath or a bare CSS selector.
	Target string
	// Nth picks one of several matches of a selector (0-based). Without it
	// several matches are AMBIGUOUS_TARGET.
	Nth *int
}

func (l Locator) spec() (spec, error) {
	nth := -1
	if l.Nth != nil {
		if *l.Nth < 0 {
			return spec{}, action.InvalidArgs("target", "nth", "is negative", "0 or more")
		}
		nth = *l.Nth
	}
	sp, err := parseTarget(l.Target, nth)
	if err == nil && sp.kind == kindRef && l.Nth != nil {
		return spec{}, action.InvalidArgs("target", "nth", "does not apply to a ref, which names one element",
			"leave nth out with a ref such as @e12, or use nth with text, role or a selector")
	}
	return sp, err
}

// ClickOptions are the parameters of Click.
type ClickOptions struct {
	Common
	Locator
	// Button is left (default), right or middle.
	Button string
	// Count is 1 (default) or 2 for a double click.
	Count int
	// Modifiers are held during the click (Shift, Control, Alt, Meta, ControlOrMeta).
	Modifiers []string
	// Position clicks at this offset from the element's top-left corner
	// instead of a point that receives the pointer.
	Position *input.Point
	// FocusOnly focuses the element without a click.
	FocusOnly bool
	// Force skips the stability and hit tests (never the visibility test).
	Force bool
}

// HoverOptions are the parameters of Hover.
type HoverOptions struct {
	Common
	Locator
	Position *input.Point
	Force    bool
}

// FocusOptions are the parameters of Focus.
type FocusOptions struct {
	Common
	Locator
}

const defaultActionTimeout = 5 * time.Second

// Click clicks an element with trusted mouse events after waiting until it
// is visible, stable, enabled and receives the pointer.
func (p *Page) Click(ctx context.Context, o ClickOptions) *action.Result {
	r := p.job(ctx, "click", o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		if o.FocusOnly {
			h, err := p.focus(ctx, sp, o.timeout(defaultActionTimeout))
			if err != nil {
				return err
			}
			p.noteHandle(ctx, r, h)
			return nil
		}
		btn := input.Left
		switch strings.ToLower(o.Button) {
		case "", "left":
		case "right":
			btn = input.Right
		case "middle":
			btn = input.Middle
		default:
			return action.InvalidArgs("click", "button", "must be left, right or middle", "left")
		}
		count := o.Count
		if count == 0 {
			count = 1
		}
		if count < 1 || count > 3 {
			return action.InvalidArgs("click", "count", "must be 1, 2 or 3", "1 or 2")
		}
		mods, err := input.ParseMods(o.Modifiers, p.o.Platform)
		if err != nil {
			return err
		}
		if err := p.middlePaste(ctx, btn); err != nil {
			return err
		}
		var via, first *handle
		if o.Position == nil {
			var lsp spec
			var ok bool
			if first, lsp, ok = p.labelStandIn(ctx, sp); ok {
				via, sp = first, lsp
			}
		}
		rd, err := p.actionable(ctx, sp, actOpts{timeout: o.timeout(defaultActionTimeout), hit: true, enabled: true,
			force: o.Force, position: o.Position})
		if err != nil {
			return err
		}
		if via != nil {
			// Report the control, not its label: the agent asked for the control.
			p.noteHandle(ctx, r, via)
			r.AddNotice("clicked_label", fmt.Sprintf("%s is hidden; clicked its label %s", via.desc(), rd.h.label()), nil)
		} else {
			if first != nil && first.rebound {
				// The look above re-bound the ref; say so as if this one had.
				rd.h.rebound = true
			}
			p.noteHandle(ctx, r, rd.h)
		}
		// A press on a locked number field would step its value (see fieldlock.go).
		if err := p.pressLock(ctx, rd.point); err != nil {
			return err
		}
		if o.Position != nil {
			ctx = exact(ctx) // the agent chose the point
		}
		return p.drv.Click(ctx, p.s, input.Target{Quad: rd.quad, Point: rd.point}, input.ClickOpts{Button: btn, Count: count, Mods: mods})
	})
	p.repeatGuard(r, "click", o.Target)
	return r
}

// labelStandIn returns the label to click in place of a hidden checkbox or
// radio (a styled control draws its label and hides the input, so a person
// clicks the label). ok is false for anything else, which is clicked as is.
// h is the target as resolved here (nil when it did not resolve).
func (p *Page) labelStandIn(ctx context.Context, sp spec) (h *handle, label spec, ok bool) {
	h, err := p.resolve(ctx, sp)
	if err != nil {
		return nil, sp, false
	}
	var f field
	if err := p.callOn(ctx, h.sess, h.obj, jsField, nil, &f); err != nil || (f.Kind != "checkbox" && f.Kind != "radio") {
		return h, sp, false
	}
	var vis bool
	if err := p.callOn(ctx, h.sess, h.obj, jsVisible, nil, &vis); err != nil {
		return h, sp, false
	}
	if vis {
		var area float64
		if err := p.callOn(ctx, h.sess, h.obj, jsClipArea, nil, &area); err != nil || area >= 4 {
			return h, sp, false
		}
	}
	lh, err := p.labelOf(ctx, h)
	if err != nil || lh == nil {
		return h, sp, false
	}
	return h, spec{raw: lh.label(), kind: kindRef, ref: lh.ref, nth: -1}, true
}

// Hover moves the pointer over an element.
func (p *Page) Hover(ctx context.Context, o HoverOptions) *action.Result {
	return p.job(ctx, "hover", o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		rd, err := p.actionable(ctx, sp, actOpts{timeout: o.timeout(defaultActionTimeout), hit: true, force: o.Force, position: o.Position})
		if err != nil {
			return err
		}
		p.noteHandle(ctx, r, rd.h)
		return p.drv.Move(ctx, p.s, rd.point, 0)
	})
}

// Focus focuses an element without clicking it.
func (p *Page) Focus(ctx context.Context, o FocusOptions) *action.Result {
	return p.job(ctx, "focus", o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		h, err := p.focus(ctx, sp, o.timeout(defaultActionTimeout))
		if err != nil {
			return err
		}
		p.noteHandle(ctx, r, h)
		return nil
	})
}

// focus resolves a target (waiting for it to appear) and focuses it.
func (p *Page) focus(ctx context.Context, sp spec, timeout time.Duration) (*handle, error) {
	rd, err := p.actionable(ctx, sp, actOpts{timeout: timeout, force: true})
	if err != nil {
		return nil, err
	}
	if _, err := cdproto.Call(ctx, rd.h.sess, dom.Focus, dom.FocusParams{BackendNodeID: cdproto.BackendNodeID(rd.h.key.Backend)}); err != nil {
		return nil, action.Wrap(err, action.CodeNotEditable, rd.h.desc()+" cannot take focus",
			"Click it instead, or focus a control inside it.")
	}
	return rd.h, nil
}

// noteHandle records the element an action used on the result, and reports it to the context's
// target sink (see WithTargetSink).
func (p *Page) noteHandle(ctx context.Context, r *action.Result, h *handle) {
	if h == nil {
		return
	}
	p.reportTarget(ctx, h)
	r.Set("target", h.desc())
	if h.rebound {
		r.AddNotice("ref_rebound", fmt.Sprintf("%s was re-rendered; the ref now points at the new %s", h.label(), h.desc()),
			map[string]any{"ref": h.label()})
	}
}

// repeatKey identifies an action repeated on the same page state.
type repeatKey struct {
	tool, target string
}

// repeatLimit is how many identical actions without any visible effect
// add a notice.
const repeatLimit = 3

// repeatGuard counts the same action on the same target with no effect;
// after repeatLimit it tells the agent to try something else.
func (p *Page) repeatGuard(r *action.Result, tool, target string) {
	if r == nil {
		return
	}
	k := repeatKey{tool, strings.TrimSpace(target)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.OK || r.Changed {
		delete(p.repeats, k)
		for o := range p.repeats {
			if r.Changed {
				delete(p.repeats, o)
			}
		}
		return
	}
	p.repeats[k]++
	if n := p.repeats[k]; n >= repeatLimit {
		r.AddNotice("no_effect_repeated", fmt.Sprintf("%s on %s ran %d times without changing the page", tool, target, n),
			map[string]any{"count": n})
	}
}
