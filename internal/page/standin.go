package page

import (
	"context"
	"fmt"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// jsHiddenControl reports a native form control a person cannot see: not
// rendered, hidden, transparent, clipped to nothing, or placed where no
// scrolling reaches (left of or above the page).
const jsHiddenControl = `function(){if(!/^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(this.tagName||''))return false;
var r=this.getBoundingClientRect(),w=this.ownerDocument.defaultView;if(r.right+w.scrollX<=0||r.bottom+w.scrollY<=0)return true;
var s=w.getComputedStyle(this),m=/^rect\((.*)\)$/.exec(s.clip),c=m&&m[1].split(/[ ,]+/).map(parseFloat);
if(c&&(c[1]<=c[3]||c[2]<=c[0]))return true;
m=/^inset\(([^a-z]*)/.exec(s.clipPath);c=m&&m[1].trim().split(/ +/);
if(c&&c.every(function(x){return /%$/.test(x)||+x===0})){c=c.map(parseFloat);var t=c[0],q=c.length>1?c[1]:t,b=c.length>2?c[2]:t,l=c.length>3?c[3]:q;
if(t+b>=100||q+l>=100)return true}
return !(` + jsVisible + `).call(this)||(` + jsClipArea + `).call(this)<4}`

func (p *Page) hiddenControl(ctx context.Context, h *handle) bool {
	var hidden bool
	err := p.callOn(ctx, h.sess, h.obj, jsHiddenControl, nil, &hidden)
	return err == nil && hidden
}

// standIn returns the element drawn in place of the hidden control h, which
// a person clicks to operate it. The snapshot decides (snapshot/standin.go),
// so what is clicked is where the control is listed. direct is set when the
// control itself takes the pointer: it lies transparent over what is drawn.
func (p *Page) standIn(ctx context.Context, h *handle) (s *handle, direct bool) {
	if t, err := p.capture(ctx); err == nil {
		n := t.Find(func(n *snapshot.Node) bool { return n.Key == h.key })
		if n != nil && n.Visible {
			if n.StandIn.IsZero() {
				return nil, true
			}
			if obj, err := p.resolveNode(ctx, h.sess, n.StandIn); err == nil {
				if s, err := p.handleForObject(ctx, h.sess, n.StandIn.FrameID, obj); err == nil {
					return nameStandIn(s), false
				}
			}
		}
	}
	// The page may have changed since, or could not be captured: its label.
	if s, err := p.labelOf(ctx, h); err == nil && s != nil {
		return s, false
	}
	return nil, false
}

func nameStandIn(s *handle) *handle {
	switch s.role {
	case "", "generic", "none":
		s.role = "element"
	case "LabelText":
		s.role = "label"
	}
	return s
}

func refSpec(h *handle) spec { return spec{raw: h.label(), kind: kindRef, ref: h.ref, nth: -1} }

// noteStandIn tells the agent that a click went to what stands in for the
// control it named.
func noteStandIn(r *action.Result, control, s *handle) {
	r.AddNotice("clicked_stand_in", fmt.Sprintf("%s is hidden; clicked %s, which the page shows in its place", control.desc(), s.label()), nil)
}

// actionableControl is actionable for a control whose value is set without
// the pointer: a hidden one is ready when its stand-in is.
func (p *Page) actionableControl(ctx context.Context, h *handle, o actOpts) (*ready, error) {
	if p.hiddenControl(ctx, h) {
		if s, _ := p.standIn(ctx, h); s != nil {
			rd, err := p.actionable(ctx, refSpec(s), o)
			if err != nil {
				return nil, err
			}
			rd.h = h
			return rd, nil
		}
	}
	return p.actionable(ctx, refSpec(h), o)
}

// reveal clicks the stand-in of a text field that is not rendered at all (a
// box that turns into a field when it is clicked), so that it can be typed in.
func (p *Page) reveal(ctx context.Context, r *action.Result, h *handle, o actOpts) error {
	if _, why, err := p.visibleQuad(ctx, h, true); err != nil || why == "" {
		return err
	}
	s, _ := p.standIn(ctx, h)
	if s == nil {
		return nil
	}
	rd, err := p.actionable(ctx, refSpec(s), o)
	if err != nil {
		return err
	}
	noteStandIn(r, h, s)
	return p.drv.Click(ctx, p.s, input.Target{Quad: rd.quad, Point: rd.point}, input.ClickOpts{Button: input.Left, Count: 1})
}
