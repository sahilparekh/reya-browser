package page

import (
	"context"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// jsActive returns the document's deep active element through open shadow
// roots, or null when nothing but the body has focus.
const jsActive = `function(){var a=document.activeElement;
for(var i=0;i<50&&a&&a.shadowRoot&&a.shadowRoot.activeElement;i++)a=a.shadowRoot.activeElement;
if(!a||a===document.body||a===document.documentElement)return null;return a}`

// activeElement finds the element that has keyboard focus, following focus
// into same-site and cross-site frames. It returns nil when nothing (or only
// a page body) has focus, and the element's focus state otherwise.
func (p *Page) activeElement(ctx context.Context) (*handle, focusState, error) {
	sess, frame := p.s, ""
	for depth := 0; depth < 16; depth++ {
		res, err := p.o.Worlds.Call(ctx, sess, cdproto.FrameID(frame), jsActive, nil, worlds.CallOptions{ObjectGroup: p.group})
		if err != nil {
			return nil, focusState{}, err
		}
		if res == nil || res.ObjectID == "" {
			return nil, focusState{Desc: "the page body"}, nil
		}
		d, err := cdproto.Call(ctx, sess, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: res.ObjectID})
		if err != nil {
			return nil, focusState{}, err
		}
		if d.Node != nil && d.Node.FrameID != "" && (strings.EqualFold(d.Node.NodeName, "IFRAME") || strings.EqualFold(d.Node.NodeName, "FRAME")) {
			child := string(d.Node.FrameID)
			if cs := p.childSession(sess, child); cs != nil {
				sess, frame = cs, ""
			} else {
				frame = child
			}
			continue
		}
		h, err := p.handleForObject(ctx, sess, frame, res.ObjectID)
		if err != nil {
			return nil, focusState{}, err
		}
		fs, err := p.focusState(ctx, h)
		return h, fs, err
	}
	return nil, focusState{Desc: "a frame nested too deeply"}, nil
}

// childSession returns the attached cross-site frame session of s whose
// target is frame, or nil when frame is rendered in s's own process.
func (p *Page) childSession(s *cdp.Session, frame string) *cdp.Session {
	for _, c := range p.childFrames(s) {
		if string(c.TargetID()) == frame {
			return c
		}
	}
	return nil
}
