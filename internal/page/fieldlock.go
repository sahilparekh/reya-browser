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

// While a tab holds a typed secret, the text fields of its documents are locked: their text
// changes only by a fill that replaces the whole value, or by the tool's own typing into a field
// whose text the tool itself put there. Masking recognises a value whole and by its first and
// last characters; a value with a character put inside it, or with an end cut off, is recognised
// by neither, and whatever the page then does with the field (a form sent with GET, a title, an
// echo) would show it.
//
// The value does not stay in the element it was typed into. A page re-renders a field (a "show
// password" toggle of a component framework puts a new input in place of the old one, holding
// the same value), copies it into another field, or reformats it (card numbers in groups, upper
// case, trimmed); a reload or history back or forward to a page not kept in the back-forward
// cache puts it back into a new document's fields. So the lock is not about the element: in a
// tab that holds a typed secret (Page.HoldsSecret: a document of the tab received one, or the tab
// shows a history entry one was typed in), a field is locked when it holds text, unless it is
// one the tool knows the text of:
//
//   - a field a secret was typed into is always locked (marked by node);
//   - a field is clean when the tool's own plain text is what it holds now: a fill replaced its
//     whole value with plain text, or the tool typed into it (type, fill, keys sent to it while
//     it was empty or clean). The text the tool left is remembered per field and compared, as
//     it is now, before each key: a page that put anything else there since makes it locked
//     again. That compares the field with plain text the tool typed, never with a secret;
//   - an empty field takes keys, and becomes clean with what they leave in it.
//
// What a locked field refuses:
//
//   - Keys (act press, act type, the characters fill and type send to another field) are checked
//     against the element that has the focus when each goes out, followed into frames and open
//     shadow roots. A locked field takes only Escape, and in a single-line field Enter and Tab
//     (or Shift+Tab) too: they submit or leave and change nothing. Every other key or character
//     is refused, whatever it would do.
//   - A fill that appends, or a type, is refused; a fill that replaces the whole value is how it
//     changes. A row of code boxes a secret was typed across is one value: a plain fill of one of
//     its boxes is refused, and a secret goes in again only from its first box.
//   - Undo and redo are refused in a tab that holds a secret, anywhere: they could bring a
//     replaced value back.
//   - A drag that could drop text or a link (a press on selected text, a form field, a link, an
//     image, a draggable element or a frame) is refused in such a tab, since a drop lands inside
//     a field's text where the pointer is.
//   - A wheel turn over a focused, locked number field steps its value: refused.
//
// Snapshots and screenshots use the same notion: in such a tab a field that holds text the tool
// does not know is shown like a password (see scrubTree, Screenshot), since a page can transform
// the value with no input at all.
//
// When the focused element cannot be told in a tab that holds a secret (a frame went away, a
// lookup failed, focus is inside a closed shadow root), the input is refused.
//
// What remains: the check and the key are two messages, as with typing a secret (secretguard.go).
// A page script that moves the focus, or writes the field, between them decides what the key
// does. The cost: a field the page filled in (a remembered user name, say) in a tab that holds a
// secret takes only whole-value fills.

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

// jsLockInfo describes the focused element for the lock: ed says it takes text, single that it
// is a text input (a single line), num a number input, and text is what it holds now, read so
// that it can be compared with the plain text the tool left there.
const jsLockInfo = `function(){var t=(this.tagName||'').toUpperCase(),v='',ed=false;
if(t==='INPUT'){var ty=(this.type||'text').toLowerCase();ed=['checkbox','radio','button','submit','reset','file','image','range','color','hidden'].indexOf(ty)<0;if(ed)v=this.value||''}
else if(t==='TEXTAREA'){ed=true;v=this.value||''}
else if(this.isContentEditable){ed=true;v=this.textContent||''}
return {ed:ed,single:t==='INPUT',num:t==='INPUT'&&(this.type||'').toLowerCase()==='number',text:v}}`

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
	Editable bool   `json:"ed"`
	Single   bool   `json:"single"`
	Num      bool   `json:"num"`
	Text     string `json:"text"`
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

// lockState reports whether a document of the page holds a typed secret now, and whether the
// tab remembers history entries one was typed in.
func (p *Page) lockState() (live, entries bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sd.live) > 0, len(p.sd.entries) > 0 || len(p.sd.within) > 0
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

// lockOn reports whether the tab holds a typed secret, so that its fields are locked; unsure
// (the tab's history could not be read) is yes.
func (p *Page) lockOn(ctx context.Context) (bool, error) {
	live, entries := p.lockState()
	if live {
		return true, nil
	}
	if !entries {
		return false, nil
	}
	held, err := p.showsSecretEntry(ctx)
	if err != nil {
		return true, err
	}
	return held, nil
}

// fieldLock refuses input of kind that would go to a locked field (see the top of this file).
// own is the field the calling action is filling or typing into, already found unlocked (or
// locked by that action's own secret): input that goes there is its own.
func (p *Page) fieldLock(ctx context.Context, own *snapshot.NodeKey, kind string) error {
	_, err := p.lockCheck(ctx, own, kind)
	return err
}

// lockCheck is fieldLock. When the input goes to a text field that is not own, it returns that
// field, so that the caller can record what the input left in it.
func (p *Page) lockCheck(ctx context.Context, own *snapshot.NodeKey, kind string) (*focusedNode, error) {
	on, err := p.lockOn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fieldLocked("the tab's history could not be read, so whether a field may hold a typed secret cannot be told")
	}
	if !on {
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
		return nil, nil
	}
	return p.lockFocused(ctx, f, kind)
}

// lockFocused decides for input of kind that goes to f, in a tab that holds a typed secret. It
// returns f when the input goes to a text field the tool may change.
func (p *Page) lockFocused(ctx context.Context, f *focusedNode, kind string) (*focusedNode, error) {
	if f.closed {
		return nil, fieldLocked("the focus is inside a closed part of the page in a tab that holds a typed secret, so where the input would go cannot be told")
	}
	var info lockInfo
	if err := p.callOn(ctx, f.sess, f.obj, jsLockInfo, nil, &info); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fieldLocked("the element that has the focus could not be told in a tab that holds a typed secret")
	}
	if !info.Editable {
		return nil, nil
	}
	if (kind == lockEnter || kind == lockTab) && info.Single || kind == lockWheel && !info.Num {
		return nil, nil
	}
	p.mu.Lock()
	marked := p.secrets[f.key]
	known, isClean := p.sd.clean[f.key]
	p.mu.Unlock()
	switch {
	case marked:
		return nil, fieldLocked("the focused field holds a secret typed by the tool, and only a fill may change it, by replacing the whole value")
	case info.Text == "" || isClean && known == info.Text:
		return f, nil
	}
	return nil, fieldLocked("the focused field holds text the tool did not put there, in a tab that holds a typed secret (the page may have " +
		"put the secret there: re-rendered, copied, reformatted or restored it), so only a fill may change it, by replacing the whole value")
}

func fieldLocked(why string) *action.Error {
	return action.New(vault.CodeFieldEditRefused, "the input was not sent: "+why+".",
		"Fill the field again to replace the whole value (fill with <secret>NAME</secret> or plain text). "+
			"Enter, Tab and Escape still work in a single-line field; click or focus another element to work elsewhere.")
}

// keyLock checks one chord of act press against the lock. It returns the text field the key goes
// to when the tool may change it, for noteText after the key.
func (p *Page) keyLock(ctx context.Context, c input.Chord) (*focusedNode, error) {
	if undoChord(c, p.o.Platform) {
		if p.HoldsSecret(ctx) {
			return nil, action.New(vault.CodeFieldEditRefused,
				"the input was not sent: undo and redo are refused in a tab that holds a typed secret, since they could bring back a value a fill replaced.",
				"Fill the field again to replace the whole value.")
		}
		return nil, nil
	}
	switch {
	case c.Mods == 0 && c.Key.Key == "Escape":
		return nil, nil
	case c.Mods == 0 && c.Key.Key == "Enter":
		return p.lockCheck(ctx, nil, lockEnter)
	case (c.Mods == 0 || c.Mods == input.ModShift) && c.Key.Key == "Tab":
		return p.lockCheck(ctx, nil, lockTab)
	}
	return p.lockCheck(ctx, nil, lockText)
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

// noteText records the text a field holds after the tool's own input went into it as the
// tool's (see secretDocs.clean). A field a secret was typed into is never recorded.
func (p *Page) noteText(ctx context.Context, sess *cdp.Session, obj runtime.RemoteObjectID, k snapshot.NodeKey) {
	var info lockInfo
	if err := p.callOn(ctx, sess, obj, jsLockInfo, nil, &info); err != nil || !info.Editable {
		p.forgetText(k)
		return
	}
	p.noteTextIs(k, info.Text)
}

// noteTextIs records v as the tool's own text in the field k.
func (p *Page) noteTextIs(k snapshot.NodeKey, v string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.secrets[k] {
		delete(p.sd.clean, k)
		return
	}
	p.sd.clean[k] = v
}

// forgetText drops what the tool knows of a field's text.
func (p *Page) forgetText(k snapshot.NodeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sd.clean, k)
}

// typingLock is the lock check run before each character an action types: the characters go to
// own (the field the action fills or types into), or, when the focus moved, to another field
// the lock lets the tool change, which is own from then on.
type typingLock struct {
	p    *Page
	own  snapshot.NodeKey
	sess *cdp.Session
	obj  runtime.RemoteObjectID
}

func (p *Page) lockGuard(own snapshot.NodeKey, sess *cdp.Session, obj runtime.RemoteObjectID) *typingLock {
	return &typingLock{p: p, own: own, sess: sess, obj: obj}
}

// check is run before each character.
func (g *typingLock) check(ctx context.Context) error {
	f, err := g.p.lockCheck(ctx, &g.own, lockText)
	if err == nil && f != nil {
		g.done(ctx)
		g.own, g.sess, g.obj = f.key, f.sess, f.obj
	}
	return err
}

// done records what the field typed into last holds now as the tool's own text.
func (g *typingLock) done(ctx context.Context) {
	if g.obj != "" {
		g.p.noteText(ctx, g.sess, g.obj, g.own)
	}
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
// secret: a fill replaced its whole value with the plain text v.
func (p *Page) unlockField(v string, keys ...snapshot.NodeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range keys {
		delete(p.secrets, k)
		p.sd.clean[k] = v
	}
}

// dropLock refuses a drag that could carry text or a link in a tab where a field holds a typed
// secret: a drop lands inside a field's text where the pointer is. src is the element the drag
// starts on, or nil for a press at a viewport point.
func (p *Page) dropLock(ctx context.Context, src *handle, at input.Point) error {
	if on, _ := p.lockOn(ctx); !on {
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

// noteCodeGroup records the row of code boxes a secret went across (see secretDocs.groups),
// replacing any row those boxes belonged to.
func (p *Page) noteCodeGroup(pin *secretPin) {
	if !pin.split() {
		return
	}
	g := []snapshot.NodeKey{pin.h.key}
	for _, b := range pin.boxes {
		g = append(g, b.key)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range g {
		for _, old := range p.sd.groups[k] {
			delete(p.sd.groups, old)
		}
	}
	for _, k := range g {
		p.sd.groups[k] = g
	}
}

// codeGroup returns the row of code boxes a secret was typed across that k is one of, or nil.
func (p *Page) codeGroup(k snapshot.NodeKey) []snapshot.NodeKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sd.groups[k]
}
