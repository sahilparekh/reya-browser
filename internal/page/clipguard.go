package page

import (
	"context"
	"encoding/json"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Input that moves text: a copy or cut chord puts what is selected on the clipboard, a paste
// chord types what the clipboard holds into the page, and a drag that starts on selected text
// (or in a form field) drops it elsewhere. None of that is typed text, so the site rules of
// secrets never see it. Options.ClipboardGuard decides; the page engine only tells it what the
// input would do. Everything here reads in our isolated world: the page cannot see it.

// clipboardKeys asks the guard about every chord of a key sequence that copies, cuts or pastes.
func (p *Page) clipboardKeys(ctx context.Context, chords []input.Chord) error {
	if p.o.ClipboardGuard == nil {
		return nil
	}
	asked := map[string]bool{}
	for _, c := range chords {
		op := input.ClipboardOp(c, p.o.Platform)
		if op == "" || asked[op] {
			continue
		}
		asked[op] = true
		if err := p.o.ClipboardGuard(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

// middlePaste asks the guard about a middle click where it pastes the primary selection (Linux).
func (p *Page) middlePaste(ctx context.Context, btn input.Button) error {
	if p.o.ClipboardGuard == nil || btn != input.Middle || !strings.EqualFold(string(p.o.Platform), "linux") {
		return nil
	}
	return p.o.ClipboardGuard(ctx, "paste")
}

// dragGuard asks the guard about a drag that starts on h (nil: at a point) when it could carry
// text: h is a form field or editable, or text is selected where it starts. When that cannot be
// told, the guard is asked too.
func (p *Page) dragGuard(ctx context.Context, h *handle) error {
	if p.o.ClipboardGuard == nil {
		return nil
	}
	if risky, err := p.dragRisk(ctx, h); err == nil && !risky {
		return nil
	}
	return p.o.ClipboardGuard(ctx, "drag")
}

// jsDragSource reports whether an element is a form field or editable, or its document has a
// selection.
const jsDragSource = `function(){var t=(this.tagName||'').toLowerCase();
if(t==='input'||t==='textarea'||t==='select'||(` + jsEditable + `)(this))return true;
var d=this.ownerDocument,s=d&&d.getSelection&&d.getSelection();return !!(s&&!s.isCollapsed)}`

// jsSelectionHere reports whether the frame's document has a selection, or its focused element
// a selected range of text.
const jsSelectionHere = `function(){var d=document,s=d.getSelection&&d.getSelection();if(s&&!s.isCollapsed)return true;
var a=d.activeElement;for(var i=0;i<50&&a&&a.shadowRoot&&a.shadowRoot.activeElement;i++)a=a.shadowRoot.activeElement;
try{if(a&&typeof a.selectionStart==='number'&&a.selectionStart!==a.selectionEnd)return true}catch(e){}return false}`

func (p *Page) dragRisk(ctx context.Context, h *handle) (bool, error) {
	if h != nil {
		var src bool
		if err := p.callOn(ctx, h.sess, h.obj, jsDragSource, nil, &src); err != nil {
			return true, err
		}
		if src {
			return true, nil
		}
	}
	return p.selectionHeld(ctx)
}

// selectionHeld reports whether text is selected in the main frame or any frame along the focus
// chain.
func (p *Page) selectionHeld(ctx context.Context) (bool, error) {
	sess, frame := p.s, ""
	for depth := 0; depth < 16; depth++ {
		held, err := p.boolIn(ctx, sess, frame, jsSelectionHere)
		if err != nil || held {
			return true, err
		}
		res, err := p.o.Worlds.Call(ctx, sess, cdproto.FrameID(frame), jsActive, nil, worlds.CallOptions{ObjectGroup: p.group})
		if err != nil {
			return true, err
		}
		if res == nil || res.ObjectID == "" {
			return false, nil
		}
		d, err := cdproto.Call(ctx, sess, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: res.ObjectID})
		if err != nil {
			return true, err
		}
		if d.Node == nil || d.Node.FrameID == "" || !(strings.EqualFold(d.Node.NodeName, "IFRAME") || strings.EqualFold(d.Node.NodeName, "FRAME")) {
			return false, nil
		}
		child := string(d.Node.FrameID)
		if cs := p.childSession(sess, child); cs != nil {
			sess, frame = cs, ""
		} else {
			frame = child
		}
	}
	return true, nil // nested too deeply to tell
}

// boolIn runs fn in our isolated world of a frame and returns its boolean result.
func (p *Page) boolIn(ctx context.Context, s *cdp.Session, frame, fn string) (bool, error) {
	res, err := p.o.Worlds.Call(ctx, s, cdproto.FrameID(frame), fn, nil, worlds.CallOptions{ObjectGroup: p.group, ReturnByValue: true})
	if err != nil {
		return false, err
	}
	var v bool
	if res != nil && len(res.Value) > 0 {
		if err := json.Unmarshal(res.Value, &v); err != nil {
			return false, err
		}
	}
	return v, nil
}
