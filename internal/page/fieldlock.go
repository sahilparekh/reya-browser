package page

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// A field that holds a secret the tool typed is locked: its text stays exactly as typed until a
// fill replaces it whole. Masking recognises the value whole and by its first and last
// characters; a value with a character put inside it, or with an end cut off, is recognised by
// neither, and whatever the page then does with the field (a form sent with GET, a title, an
// echo) would show it. So no input may change part of it:
//
//   - Keys (act press, act type, the characters fill and type send to another field) are checked
//     against the element that has the focus when each goes out, followed into frames and open
//     shadow roots. In a field that holds a typed secret only Escape is pressed, and in a
//     single-line one Enter and Tab (or Shift+Tab) too: they submit or leave and change nothing.
//     Every other key or character is refused, whatever it would do.
//   - A fill that appends, or a type, into such a field is refused; a fill that replaces the
//     whole value is how it changes. Replaced with plain text, the field holds no secret any
//     more and is unlocked.
//   - Undo and redo are refused in a tab that holds a secret, anywhere: they could bring a
//     replaced value back into a field that is no longer locked.
//   - A drag that could drop text or a link (a press on selected text, a form field, a link, an
//     image, a draggable element or a frame) is refused in such a tab, since a drop lands inside
//     a field's text where the pointer is.
//   - A wheel turn over a focused number field steps its value: refused when the field is locked.
//
// A document loaded into a history entry a secret was typed in (a reload, or history back or
// forward to a page not kept in the back-forward cache) may get the field's value back from the
// browser, in a field this engine never typed into. While the tab shows such an entry, every
// field that holds text is treated as locked, except in a document that first received a secret
// while its entry held none (secretDocs.fresh): only there are the fields known that hold one.
// A fill that replaces a field's whole value is its own input and is not refused.
//
// When the focused element cannot be told in a tab that holds a secret (a frame went away, a
// lookup failed, focus is inside a closed shadow root beside a locked field), the input is
// refused. Nothing here reads or compares what a field holds with a secret: only whether it was
// marked when a secret was typed into it, and whether it is empty.
//
// What remains: the check and the key are two messages, as with typing a secret (secretguard.go).
// A page script that moves the focus between them decides where the key goes.

// Kinds of input the lock tells apart.
const (
	lockText  = ""      // a character, or a key that edits, selects or moves the caret
	lockEnter = "Enter" // submits a single-line field
	lockTab   = "Tab"   // leaves a single-line field
	lockWheel = "wheel" // a wheel turn, which steps a focused number field
)

// jsFocusDeep returns the element that has the focus in this frame's document, through open
// shadow roots (the body included), or null.
const jsFocusDeep = `function(){var a=document.activeElement;
for(var i=0;i<50&&a&&a.shadowRoot&&a.shadowRoot.activeElement;i++)a=a.shadowRoot.activeElement;return a||null}`

// jsLockInfo describes the focused element for the lock: single says a text input (a single
// line), num a number input, text that it takes text and holds some (its length only).
const jsLockInfo = `function(){var t=(this.tagName||'').toUpperCase(),v='',ed=false;
if(t==='INPUT'){var ty=(this.type||'text').toLowerCase();ed=['checkbox','radio','button','submit','reset','file','image','range','color','hidden'].indexOf(ty)<0;if(ed)v=this.value||''}
else if(t==='TEXTAREA'){ed=true;v=this.value||''}
else if(this.isContentEditable){ed=true;v=this.textContent||''}
return {single:t==='INPUT',num:t==='INPUT'&&(this.type||'').toLowerCase()==='number',text:ed&&v.length>0}}`

// jsDragCarries reports whether a press on this node could start a drag that carries text or a
// link: its document has a selection, or it is (or is inside) a form field, an editable, a link,
// an image, a frame or an element marked draggable.
const jsDragCarries = `function(){var d=this.ownerDocument||this,s=d.getSelection&&d.getSelection();if(s&&!s.isCollapsed)return true;
for(var n=this,i=0;n&&i<500;i++){if(n.nodeType===1){var t=(n.tagName||'').toUpperCase();
if((t==='A'||t==='AREA')&&(n.hasAttribute('href')||n.hasAttribute('xlink:href')))return true;
if(['IMG','IFRAME','FRAME','OBJECT','EMBED','INPUT','TEXTAREA','SELECT'].indexOf(t)>=0||n.isContentEditable||n.getAttribute('draggable')==='true')return true}
n=n.parentNode||n.host}
return false}`

type lockInfo struct {
	Single bool `json:"single"`
	Num    bool `json:"num"`
	Text   bool `json:"text"`
}

// focusedNode is the element keys go to now.
type focusedNode struct {
	sess *cdp.Session
	key  snapshot.NodeKey
	obj  runtime.RemoteObjectID
	// closed: the element hosts a closed shadow root, so the element inside it that has the
	// focus cannot be told.
	closed bool
}

var errFocusUnknown = errors.New("page: the focused element could not be told")

// focusedField finds the element that has the focus, following it into same-site and cross-site
// frames and open shadow roots. nil means nothing in the page has it.
func (p *Page) focusedField(ctx context.Context) (*focusedNode, error) {
	sess, frame := p.s, ""
	pierce := true
	for depth := 0; depth < 16; depth++ {
		res, err := p.o.Worlds.Call(ctx, sess, cdproto.FrameID(frame), jsFocusDeep, nil, worlds.CallOptions{ObjectGroup: p.group})
		if err != nil {
			return nil, err
		}
		if res == nil || res.ObjectID == "" {
			return nil, nil
		}
		d, err := cdproto.Call(ctx, sess, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: res.ObjectID, Pierce: &pierce})
		if err != nil {
			return nil, err
		}
		if d.Node == nil {
			return nil, errFocusUnknown
		}
		if d.Node.FrameID != "" && (strings.EqualFold(d.Node.NodeName, "IFRAME") || strings.EqualFold(d.Node.NodeName, "FRAME")) {
			child := string(d.Node.FrameID)
			if cs := p.childSession(sess, child); cs != nil {
				sess, frame = cs, ""
			} else {
				frame = child
			}
			continue
		}
		fid := frame
		if fid == "" {
			fid = string(sess.TargetID())
		}
		loader, _, found, err := frameDoc(ctx, sess, fid)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errFocusUnknown
		}
		f := &focusedNode{sess: sess, obj: res.ObjectID,
			key: snapshot.NodeKey{FrameID: fid, LoaderID: loader, Backend: int64(d.Node.BackendNodeID)}}
		for _, sr := range d.Node.ShadowRoots {
			if sr != nil && sr.ShadowRootType == cdproto.ShadowRootTypeClosed {
				f.closed = true
			}
		}
		return f, nil
	}
	return nil, errFocusUnknown
}

// lockState reports whether a live document of the page has a field a secret was typed into,
// and whether the tab remembers history entries one was typed in.
func (p *Page) lockState() (live, entries bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.secrets {
		if _, ok := p.sd.live[k.Doc()]; ok {
			live = true
			break
		}
	}
	return live, len(p.sd.entries) > 0 || len(p.sd.within) > 0
}

// showsSecretEntry reports whether the tab shows a history entry a secret was typed in.
func (p *Page) showsSecretEntry(ctx context.Context) (bool, error) {
	cur, h, err := p.tabHistory(ctx)
	if err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resolveWithinLocked(h)
	return slices.Contains(p.sd.entries, cur), nil
}

// fieldLock refuses input of kind that would go to a locked field (see the top of this file).
// own is the field the calling action is filling or typing into, already found unlocked (or
// locked by that action's own secret): input that goes there is its own.
func (p *Page) fieldLock(ctx context.Context, own *snapshot.NodeKey, kind string) error {
	_, err := p.lockCheck(ctx, own, kind)
	return err
}

// lockCheck is fieldLock, and returns the element the input would go to when it is known and
// allowed.
func (p *Page) lockCheck(ctx context.Context, own *snapshot.NodeKey, kind string) (*snapshot.NodeKey, error) {
	live, entries := p.lockState()
	if !live && !entries {
		return nil, nil
	}
	f, err := p.focusedField(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fieldLocked("the element that has the focus could not be told in a tab that holds a typed secret")
	}
	if f == nil {
		return nil, nil
	}
	if own != nil && f.key == *own && !f.closed {
		return &f.key, nil
	}
	if err := p.lockFocused(ctx, f, entries, kind); err != nil {
		return nil, err
	}
	return &f.key, nil
}

// lockFocused decides for input of kind that goes to f.
func (p *Page) lockFocused(ctx context.Context, f *focusedNode, entries bool, kind string) error {
	p.mu.Lock()
	marked := p.secrets[f.key]
	clean := p.sd.clean[f.key]
	_, liveDoc := p.sd.live[f.key.Doc()]
	fresh := liveDoc && p.sd.fresh[f.key.Doc()]
	beside := false
	if f.closed {
		for k := range p.secrets {
			if k.Doc() == f.key.Doc() {
				beside = true
				break
			}
		}
	}
	p.mu.Unlock()
	if beside {
		return fieldLocked("the focus is inside a closed part of the page, beside a field that holds a typed secret, so where the input would go cannot be told")
	}
	if !marked && (fresh || clean || !entries) {
		return nil
	}
	var info lockInfo
	if err := p.callOn(ctx, f.sess, f.obj, jsLockInfo, nil, &info); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fieldLocked("the element that has the focus could not be told in a tab that holds a typed secret")
	}
	free := (kind == lockEnter || kind == lockTab) && info.Single || kind == lockWheel && !info.Num
	if marked {
		if free {
			return nil
		}
		return fieldLocked("the focused field holds a secret typed by the tool, and only a fill may change it, by replacing the whole value")
	}
	// A document that was not fresh when a secret was typed into it, or that the tool never typed
	// into, in a tab that remembers entries a secret was typed in: the browser may have put the
	// secret back into any of its text fields.
	if free || !info.Text {
		return nil
	}
	held, err := p.showsSecretEntry(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fieldLocked("the tab's history could not be read, and the focused field may hold a typed secret the browser put back")
	}
	if !held {
		return nil
	}
	return fieldLocked("this page was loaded again (a reload, or history back or forward) after a secret was typed in it, and the browser " +
		"may have put the secret back into the focused field, so only a fill may change it, by replacing the whole value")
}

func fieldLocked(why string) *action.Error {
	return action.New(vault.CodeFieldEditRefused, "the input was not sent: "+why+".",
		"Fill the field again to replace the whole value (fill with <secret>NAME</secret> or plain text). "+
			"Enter, Tab and Escape still work in a single-line field; click or focus another element to work elsewhere.")
}

// keyLock checks one chord of act press against the lock.
func (p *Page) keyLock(ctx context.Context, c input.Chord) error {
	if undoChord(c, p.o.Platform) {
		if p.HoldsSecret(ctx) {
			return action.New(vault.CodeFieldEditRefused,
				"the input was not sent: undo and redo are refused in a tab that holds a typed secret, since they could bring back a value a fill replaced.",
				"Fill the field again to replace the whole value.")
		}
		return nil
	}
	switch {
	case c.Mods == 0 && c.Key.Key == "Escape":
		return nil
	case c.Mods == 0 && c.Key.Key == "Enter":
		return p.fieldLock(ctx, nil, lockEnter)
	case (c.Mods == 0 || c.Mods == input.ModShift) && c.Key.Key == "Tab":
		return p.fieldLock(ctx, nil, lockTab)
	}
	return p.fieldLock(ctx, nil, lockText)
}

// undoChord reports a chord that undoes or redoes an edit: Control or Meta with Z or Y, the
// macOS undo and redo commands, and Alt+Backspace (undo outside macOS).
func undoChord(c input.Chord, plat input.Platform) bool {
	for _, cmd := range input.EditCommands(c, plat) {
		if cmd == "undo" || cmd == "redo" {
			return true
		}
	}
	switch c.Key.Code {
	case "KeyZ", "KeyY":
		return c.Mods&(input.ModCtrl|input.ModMeta) != 0
	case "Backspace":
		return c.Mods&input.ModAlt != 0 && !plat.Mac()
	}
	return false
}

// lockGuard returns the check run before each character an action types into own. When the
// focus moved to another field that is found unlocked, that field is the action's own from then
// on.
func (p *Page) lockGuard(own snapshot.NodeKey) func(context.Context) error {
	return func(ctx context.Context) error {
		k, err := p.lockCheck(ctx, &own, lockText)
		if err == nil && k != nil && *k != own {
			own = *k
			p.markClean(own)
		}
		return err
	}
}

// markClean records that a field holds no value the browser put back (see secretDocs.clean).
func (p *Page) markClean(k snapshot.NodeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sd.clean[k] = true
}

// typeChecked types text with check run before each character: through the humanized driver's
// checkpoint, or one character at a time (as the plain driver types anyway).
func (p *Page) typeChecked(ctx context.Context, text string, check func(context.Context) error) error {
	if check == nil {
		return p.drv.TypeText(ctx, p.s, text)
	}
	if p.human() != nil {
		return p.drv.TypeText(withInput(ctx, func(co *input.CallOptions) { co.Checkpoint = check }), p.s, text)
	}
	for _, r := range text {
		if err := check(ctx); err != nil {
			return err
		}
		if err := p.drv.TypeText(ctx, p.s, string(r)); err != nil {
			return err
		}
	}
	return nil
}

// unlockField forgets that a field (and the element inside it that took the text) holds a typed
// secret: a fill replaced its whole value with plain text.
func (p *Page) unlockField(keys ...snapshot.NodeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range keys {
		delete(p.secrets, k)
		p.sd.clean[k] = true
	}
}

// dropLock refuses a drag that could carry text or a link in a tab where a field holds a typed
// secret: a drop lands inside a field's text where the pointer is. src is the element the drag
// starts on, or nil for a press at a viewport point.
func (p *Page) dropLock(ctx context.Context, src *handle, at input.Point) error {
	live, entries := p.lockState()
	if !live && entries {
		held, err := p.showsSecretEntry(ctx)
		live = err != nil || held
	}
	if !live {
		return nil
	}
	carries, err := p.dragCarries(ctx, src, at)
	if err == nil && !carries {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return action.New(vault.CodeFieldEditRefused,
		"the drag was not started: in a tab that holds a typed secret, a drag that could carry text or a link is refused, since its drop could land inside the secret's field.",
		"Fill the field again to replace the whole value; use click and fill to work with the page.")
}

// dragCarries reports whether a drag starting on src, or at the point, could carry text or a
// link.
func (p *Page) dragCarries(ctx context.Context, src *handle, at input.Point) (bool, error) {
	if src != nil {
		var c bool
		err := p.callOn(ctx, src.sess, src.obj, jsDragCarries, nil, &c)
		return c || err != nil, err
	}
	sx, sy := 0.0, 0.0
	if lm, err := cdproto.Call(ctx, p.s, page.GetLayoutMetrics, cdproto.Empty{}); err == nil && lm.CSSLayoutViewport != nil {
		sx, sy = float64(lm.CSSLayoutViewport.PageX), float64(lm.CSSLayoutViewport.PageY)
	}
	f := false
	res, err := cdproto.Call(ctx, p.s, dom.GetNodeForLocation, dom.GetNodeForLocationParams{
		X: int64(math.Round(at.X + sx)), Y: int64(math.Round(at.Y + sy)), IncludeUserAgentShadowDOM: &f, IgnorePointerEventsNone: &f,
	})
	if err != nil {
		var pe *cdp.ProtocolError
		if errors.As(err, &pe) && strings.Contains(pe.Message, "No node") {
			return false, nil
		}
		return true, err
	}
	frame := string(res.FrameID)
	if frame == "" {
		frame = string(p.s.TargetID())
	}
	obj, err := p.resolveNode(ctx, p.s, snapshot.NodeKey{FrameID: frame, Backend: int64(res.BackendNodeID)})
	if err != nil {
		return true, err
	}
	var c bool
	err = p.callOn(ctx, p.s, obj, jsDragCarries, nil, &c)
	return c || err != nil, err
}
