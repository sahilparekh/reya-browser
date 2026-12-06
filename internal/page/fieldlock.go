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

// The secret rules of a tab. A value typed into a page does not stay in the element it was typed
// into, nor in its document. A page re-renders a field (a "show password" toggle of a component
// framework puts a new input in place of the old one, holding the same value), copies it into
// another field, or reformats it (card numbers in groups, upper case, trimmed); a reload or
// history back or forward puts it back into a new document's fields; and the site shows it again
// later: a settings form that was saved comes back, in a new document or another tab, with the
// saved value in its field. Masking recognises a value whole and by its first and last
// characters; a value with a character put inside it, or with an end cut off, is recognised by
// neither, and whatever the page then does with the field (a form sent with GET, a title, an
// echo) would show it.
//
// So the rules are not about the element, the document or the history entry, but about every
// tab the value may be shown in. A tab is under the secret rules (lockOn) when
//
//   - it holds a typed secret: a document of the tab received one, or the tab shows a history
//     entry one was typed in (Page.HoldsSecret); or
//   - Options.SecretRules says so: the tab is one a typed secret reached, or it shows, in its
//     page or in a frame, a site one reached, in this session or an earlier session of its kept
//     profile; or
//   - neither can be told (the tab's history or frames could not be read).
//
// In such a tab a field (an input, a text area, an editable element) that holds text is locked
// and hidden, unless it is one the tool knows the text of:
//
//   - a field a secret was typed into is always locked (marked by node);
//   - a field is known when the tool's own plain text is what it holds now: a fill replaced its
//     whole value with plain text and the field then held exactly that text, or the tool typed
//     into it while it was empty or known and the field then held what it held before with the
//     typed text put in (see explained). The text is remembered per field and compared, as it is
//     now, before each key: a page that put anything else there since, or inside the tool's own
//     input (an inline completion), makes it locked again; one that only reformats what was
//     typed (case, separators) does not. That compares the field with plain text the tool typed,
//     never with a secret;
//   - an empty field takes keys, and becomes known with what they leave in it.
//
// What a locked field refuses:
//
//   - Keys (act press, act type, the characters fill and type send to another field) are checked
//     against the element that has the focus when each goes out, followed into frames and open
//     shadow roots. A locked field takes only Escape, and in a single-line field Enter and Tab
//     (or Shift+Tab) too: they submit or leave and change nothing. Every other key or character
//     is refused, whatever it would do.
//   - Text goes only where the tool can account for it. An element that takes keys for text kept
//     elsewhere is locked whatever it holds, for keys and for a fill alike: one with an edit
//     context, and a field too small to be one a person types into or lying off the document
//     (the hidden input of a code editor, a canvas editor or a terminal). What such an editor
//     holds is page text the tool never typed, and a key sent there would edit it. One such
//     input is told apart: an empty input declared for a one-time code
//     (autocomplete="one-time-code"), which a code widget keeps out of sight while it draws the
//     digits itself, takes a secret typed whole (lockCode). Outside a
//     text field (a button, a list, the page itself) a character, Backspace, Delete and the
//     like are refused too, since a widget that handles keys itself could be such an editor;
//     the keys that move, choose and press still go there (Enter, Tab, Escape, arrows, Page Up
//     and Down, Home, End, shortcuts with Control, Meta or Alt, and Space on a button).
//   - A fill that appends, or a type, is refused; a fill that replaces the whole value is how it
//     changes. A row of code boxes a secret was typed across is one value: a plain fill of one of
//     its boxes is refused, and a secret goes in again only from its first box.
//   - Undo and redo are refused in a tab under the rules, anywhere: they could bring a replaced
//     value back.
//   - A drag that could drop text or a link (a press on selected text, a form field, a link, an
//     image, a draggable element or a frame) is refused in such a tab, since a drop lands inside
//     a field's text where the pointer is.
//   - A wheel turn over a focused, locked number field steps its value, and so does a press on
//     the arrows of a number field: both are refused (a press anywhere on a locked number field
//     is, since the arrows are part of it).
//
// Everything the agent is shown uses the same notion: in such a tab a field that holds text the
// tool does not know is shown like a password in snapshots, covered in screenshots and left out
// of read, and no message repeats what a field holds (see scrubTree, Screenshot, ownText), since
// a page can transform the value with no input at all.
//
// When the focused element cannot be told in a tab under the rules (a frame went away, a lookup
// failed, focus is inside a closed shadow root), the input is refused.
//
// What remains: the check and the key are two messages, as with typing a secret (secretguard.go).
// A page script that moves the focus, or writes the field, between them decides what the key
// does. A page's own controls still work when clicked (an on-screen keypad, a clear or format
// button): what they leave in a field stays hidden there. The cost: in a tab under the rules a
// field the page filled in (a remembered user name, a saved setting, a draft in an editor) is
// not shown and takes only whole-value fills.

// Kinds of input the lock tells apart.
const (
	lockText  = ""      // a character, or a key that takes text out (Backspace, Delete and the like)
	lockSpace = "Space" // the space bar: a character in a field, a press on a button
	lockMove  = "move"  // any other key: it moves the caret or the selection, or is a shortcut
	lockEnter = "Enter" // submits a single-line field
	lockTab   = "Tab"   // leaves a single-line field
	lockWheel = "wheel" // a wheel turn, which steps a focused number field
	lockPress = "press" // a pointer press, which steps a number field when it lands on its arrows
	lockCode  = "code"  // characters that may be a secret typed whole into a one-time-code input
)

// jsFocusDeep returns the element that has the focus in this frame's document, through open
// shadow roots (the body included), or null.
const jsFocusDeep = `function(){var a=document.activeElement;
for(var i=0;i<50&&a&&a.shadowRoot&&a.shadowRoot.activeElement;i++)a=a.shadowRoot.activeElement;return a||null}`

// jsFieldBox is a script function that reports whether an element has the box of a field a
// person types into: at least 8 by 8 CSS pixels once cut by the ancestors that clip it, and not
// off the document's top or left edge, where no scrolling reaches it. The hidden input of a code
// editor, a canvas editor or a terminal has no such box, nor has the frame some editors keep
// theirs in.
const jsFieldBox = `function(e){var r=e.getBoundingClientRect(),x0=r.left,y0=r.top,x1=r.right,y1=r.bottom;
var up=function(n){return n.parentElement||(n.getRootNode&&n.getRootNode().host)||null};
for(var n=up(e),i=0;n&&n.nodeType===1&&i<300;n=up(n),i++){var cs=getComputedStyle(n);
if(cs.overflowX!=='visible'||cs.overflowY!=='visible'){var c=n.getBoundingClientRect();x0=Math.max(x0,c.left);y0=Math.max(y0,c.top);x1=Math.min(x1,c.right);y1=Math.min(y1,c.bottom)}}
return x1-x0>=8&&y1-y0>=8&&x1+window.scrollX>0&&y1+window.scrollY>0}`

// jsFrameBox reports whether a frame's element has the box of a field (see jsFieldBox).
const jsFrameBox = `function(){return (` + jsFieldBox + `)(this)}`

// jsLockInfo describes the focused element for the lock. ed says it takes text: an input of a
// type that holds text, a text area, an editable element, an element with an edit context, or
// one with the role of a text box. single says it is a text input (a single line), num a number
// input, rich that its text is its text content (line breaks are elements there), and text is
// what it holds now, read so that it can be compared with the plain text the tool left there.
// opaque says what it holds is not what keys sent to it change: it has an edit context (the
// page's script keeps the text), or it has not the box of a field (see jsFieldBox). button says
// a press of the space bar on it is a click.
const jsLockInfo = `function(){var t=(this.tagName||'').toUpperCase(),v='',ed=false,rich=false,opaque=false,btn=false;
var role=((this.getAttribute&&this.getAttribute('role'))||'').trim().toLowerCase();
if(t==='INPUT'){var ty=(this.type||'text').toLowerCase();ed=['checkbox','radio','button','submit','reset','file','image','range','color','hidden'].indexOf(ty)<0;if(ed)v=this.value||'';else btn=ty!=='hidden'}
else if(t==='TEXTAREA'){ed=true;v=this.value||''}
else if((` + jsEditable + `)(this)){ed=true;rich=true;v=this.textContent||''}
else if(this.editContext){ed=true;opaque=true}
else if(role==='textbox'||role==='searchbox'){ed=true;rich=true;v=this.textContent||''}
else btn=t==='BUTTON'||t==='SELECT'||t==='SUMMARY'||t==='OPTION'||(t==='A'||t==='AREA')&&this.hasAttribute('href')||
['button','checkbox','radio','switch','menuitem','menuitemcheckbox','menuitemradio','option','tab','link','treeitem'].indexOf(role)>=0;
if(ed&&!opaque)opaque=!(` + jsFieldBox + `)(this);
return {ed:ed,single:t==='INPUT',num:t==='INPUT'&&(this.type||'').toLowerCase()==='number',rich:rich,text:v,opaque:opaque,button:btn,
code:ed&&t==='INPUT'&&(this.getAttribute('autocomplete')||'').toLowerCase().split(/\s+/).indexOf('one-time-code')>=0}}`

// jsDragCarries reports whether a press on this node could start a drag that carries text or a
// link: its document has a selection, or it is (or is inside) a form field, an editable, a link,
// an image, a frame or an element marked draggable.
const jsDragCarries = `function(){var d=this.ownerDocument||this,s=d.getSelection&&d.getSelection();if(s&&!s.isCollapsed)return true;
var ED=` + jsEditable + `;
for(var n=this,i=0;n&&i<500;i++){if(n.nodeType===1){var t=(n.tagName||'').toUpperCase();
if((t==='A'||t==='AREA')&&(n.hasAttribute('href')||n.hasAttribute('xlink:href')))return true;
if(['IMG','IFRAME','FRAME','OBJECT','EMBED','INPUT','TEXTAREA','SELECT'].indexOf(t)>=0||ED(n)||n.getAttribute('draggable')==='true')return true}
n=n.parentNode||n.host}
return false}`

type lockInfo struct {
	Editable bool   `json:"ed"`
	Single   bool   `json:"single"`
	Num      bool   `json:"num"`
	Rich     bool   `json:"rich"`
	Text     string `json:"text"`
	Opaque   bool   `json:"opaque"`
	Button   bool   `json:"button"`
	// Code: an input the page declares as the one a one-time code goes into.
	Code bool `json:"code"`
}

// focusedNode is the element keys go to now.
type focusedNode struct {
	sess *cdp.Session
	key  snapshot.NodeKey
	obj  runtime.RemoteObjectID
	// closed: the element hosts a closed shadow root, so the element inside it that has the
	// focus cannot be told.
	closed bool
	// text is what the field held when the lock let input through to it (empty, or the tool's
	// own text), and rich says it is an editable element.
	text string
	rich bool
	// pointed: the element is the one under the pointer, not the one that has the focus.
	pointed bool
	// offstage: a frame the element is in has not the box of a field (see jsFieldBox).
	offstage bool
}

// noun names the element in a refusal.
func (f *focusedNode) noun() string {
	if f.pointed {
		return "the field under the pointer"
	}
	return "the focused field"
}

var errFocusUnknown = errors.New("page: the focused element could not be told")

// focusedField finds the element that has the focus, following it into same-site and cross-site
// frames and open shadow roots. nil means nothing in the page has it.
func (p *Page) focusedField(ctx context.Context) (*focusedNode, error) {
	sess, frame := p.s, ""
	pierce := true
	offstage := false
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
			var box bool
			if err := p.callOn(ctx, sess, res.ObjectID, jsFrameBox, nil, &box); err != nil || !box {
				offstage = true
			}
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
		f := &focusedNode{sess: sess, obj: res.ObjectID, offstage: offstage,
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

// lockOn reports whether the tab is under the secret rules (see the top of this file): it holds
// a typed secret, or Options.SecretRules says a typed secret may have reached it. Unsure (the
// tab's history or its frames could not be read) is yes, with the error.
func (p *Page) lockOn(ctx context.Context) (bool, error) {
	live, entries := p.lockState()
	if live {
		return true, nil
	}
	if entries {
		held, err := p.showsSecretEntry(ctx)
		if err != nil {
			return true, err
		}
		if held {
			return true, nil
		}
	}
	if p.o.SecretRules == nil {
		return false, nil
	}
	on, err := p.o.SecretRules(ctx)
	if err != nil {
		return true, err
	}
	return on, nil
}

// UnderSecretRules reports whether the tab is under the secret rules: its fields are locked and
// hidden unless the tool knows their text. Unsure is yes.
func (p *Page) UnderSecretRules(ctx context.Context) bool {
	on, err := p.lockOn(ctx)
	return on || err != nil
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
		return nil, fieldLocked("the tab's history or frames could not be read, so whether a field may hold a typed secret cannot be told")
	}
	if !on {
		return nil, nil
	}
	f, err := p.focusedField(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fieldLocked("the element that has the focus could not be told" + lockWhere)
	}
	if f == nil {
		return nil, nil
	}
	if own != nil && f.key == *own && !f.closed {
		return nil, nil
	}
	return p.lockFocused(ctx, f, kind)
}

// lockWhere says, in a refusal, which tabs the lock is about.
const lockWhere = " in a tab a typed secret may have reached"

// lockFocused decides for input of kind that goes to f, in a tab under the secret rules. It
// returns f when the input goes to a text field the tool may change.
func (p *Page) lockFocused(ctx context.Context, f *focusedNode, kind string) (*focusedNode, error) {
	if f.closed {
		return nil, fieldLocked("the focus is inside a closed part of the page" + lockWhere + ", so where the input would go cannot be told")
	}
	var info lockInfo
	if err := p.callOn(ctx, f.sess, f.obj, jsLockInfo, nil, &info); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fieldLocked("the element that has the focus could not be told" + lockWhere)
	}
	if !info.Editable {
		// Not a text field: a key goes to the page's own handlers. One that puts a character in
		// or takes text out could be editing text a widget keeps in the page, which nothing here
		// can account for, so only keys that move, choose or press go there.
		if kind == lockText || kind == lockCode || kind == lockSpace && !info.Button {
			return nil, keysLocked("the focus is not in a text field, and" + lockWhere + " a character or a deleting key goes only into a " +
				"text field whose text the tool knows: a widget that handles keys itself could be editing text that holds the secret")
		}
		return nil, nil
	}
	if (kind == lockEnter || kind == lockTab) && info.Single || (kind == lockWheel || kind == lockPress) && !info.Num {
		return nil, nil
	}
	p.mu.Lock()
	marked := p.secrets[f.key]
	known, isClean := p.sd.clean[f.key]
	p.mu.Unlock()
	switch {
	case marked:
		return nil, fieldLocked(f.noun() + " holds a secret typed by the tool, and only a fill may change it, by replacing the whole value")
	case kind == lockCode && info.Code && !f.offstage && info.Text == "":
		// An empty input declared for a one-time code holds the code as its own value, however
		// small the widget that draws the digits keeps it.
		f.text, f.rich = "", false
		return f, nil
	case (info.Opaque || f.offstage) && kind != lockPress && kind != lockWheel:
		return nil, keysLocked(f.noun() + " takes keys for an editor or a widget that keeps its text elsewhere (it has an edit context, or it is " +
			"smaller than a field a person types into)" + lockWhere + ", so what a key would change there cannot be told")
	case info.Text == "" || isClean && known == info.Text:
		f.text, f.rich = info.Text, info.Rich
		return f, nil
	}
	return nil, fieldLocked(f.noun() + " holds text the tool did not put there" + lockWhere + " (the page may have " +
		"put the secret there: re-rendered, copied, reformatted, restored or shown it again), so only a fill may change it, by replacing the whole value")
}

// keysLocked is the refusal of keys that would go where the tool cannot account for what they
// change: outside a text field, or into the hidden input of an editor.
func keysLocked(why string) *action.Error {
	return action.New(vault.CodeFieldEditRefused, "the input was not sent: "+why+".",
		"Fill a text field (fill replaces its whole value), or click the page's own controls. Enter, Tab, Escape, the arrow keys, "+
			"Page Up, Page Down, Home and End still go to an element that is not a text field, and Space to a button.")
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
		if on, err := p.lockOn(ctx); on || err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, action.New(vault.CodeFieldEditRefused,
				"the input was not sent: undo and redo are refused"+lockWhere+", since they could bring back a value a fill replaced.",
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
	return p.lockCheck(ctx, nil, chordKind(c))
}

// chordKind is what a chord does where it lands, for the lock: lockText for a character and for
// a key that takes text out or puts it in (Backspace, Delete, Insert and the editing keys of
// some keyboards), lockSpace for the space bar, lockMove for anything else. In a locked field
// all three are refused; outside a text field only the first is, and Space where it is not a
// press on a button.
func chordKind(c input.Chord) string {
	switch c.Key.Key {
	case "Backspace", "Delete", "Insert", "Clear", "Cut", "Paste", "Undo", "Redo", "EraseEof", "CrSel", "ExSel":
		return lockText
	case "Enter":
		return lockMove
	}
	switch t := chordText(c); {
	case t == " ":
		return lockSpace
	case t != "":
		return lockText
	}
	return lockMove
}

// chordText is the text a chord of act press types into a field: the key's character when no
// modifier but Shift is held, a line break for Enter, and nothing for any other key.
func chordText(c input.Chord) string {
	if c.Mods&^input.ModShift != 0 {
		return ""
	}
	t := c.Key.Text
	if c.Mods&input.ModShift != 0 && c.Key.ShiftText != "" {
		t = c.Key.ShiftText
	}
	if t == "\r" {
		t = "\n"
	}
	return t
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

// explained reports whether now, the text of a field, is what before (the text the field held,
// empty or the tool's own) and typed (text the tool sent to it since) account for: before, with
// a piece of typed put in, in place of any part of it. Every character of such a text is one
// the tool put there. Keys that delete or only move the caret type nothing, and leave before
// with a part taken out. A piece of typed, not all of it, is what a field holds when it took
// only some of the characters (a length limit, a row of boxes that passes the focus on).
// In an editable element (rich) line breaks are elements, so white space is left out of the
// comparison.
//
// A page that reformats what is typed (upper case, digits in groups, a mask's separators) leaves
// the tool's own letters and digits in their order, so a text that differs from such an account
// only in case and in characters that are neither letters nor digits is the tool's own too.
func explained(before, typed, now string, rich bool) bool {
	if rich {
		strip := func(s string) string { return strings.Join(strings.Fields(s), "") }
		before, typed, now = strip(before), strip(typed), strip(now)
	}
	if len(now) > maxExplained || len(before) > maxExplained {
		return false
	}
	return pieceIn(before, typed, now) || pieceIn(alnum(before), alnum(typed), alnum(now))
}

// pieceIn reports whether now is before with a piece of typed in place of a part of it.
func pieceIn(before, typed, now string) bool {
	// The longest start of now that is a start of before, and the longest end of now that is an
	// end of before. What lies between a start and an end taken from before must be a piece of
	// typed; taking as much as possible from before leaves the shortest piece, and a longer
	// piece is in typed only if the shorter one inside it is, so only those splits are tried.
	pre := 0
	for pre < len(now) && pre < len(before) && now[pre] == before[pre] {
		pre++
	}
	suf := 0
	for suf < len(now) && suf < len(before) && now[len(now)-1-suf] == before[len(before)-1-suf] {
		suf++
	}
	most := min(pre+suf, len(before), len(now))
	for i := max(0, most-suf); i <= min(pre, most); i++ {
		if strings.Contains(typed, now[i:len(now)-(most-i)]) {
			return true
		}
	}
	return false
}

// maxExplained bounds the text explained compares (bytes); a longer text is not the tool's own.
const maxExplained = 1 << 20

// noteText records what a field holds after the tool's own input went into it as the tool's
// text (see secretDocs.clean), when before and typed account for it (see explained); anything
// else in the field is the page's doing, and the field is forgotten: locked and hidden in a tab
// under the secret rules. A field a secret was typed into is never recorded.
func (p *Page) noteText(ctx context.Context, sess *cdp.Session, obj runtime.RemoteObjectID, k snapshot.NodeKey, before, typed string) {
	var info lockInfo
	if err := p.callOn(ctx, sess, obj, jsLockInfo, nil, &info); err != nil || !info.Editable {
		p.forgetText(k)
		return
	}
	if !explained(before, typed, info.Text, info.Rich) {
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

// knownText reports whether v, the text the field k holds, is empty or the tool's own.
func (p *Page) knownText(k snapshot.NodeKey, v string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.secrets[k] {
		return false
	}
	known, ok := p.sd.clean[k]
	return v == "" || ok && known == v
}

// typingLock is the lock check run before each character an action types: the characters go to
// own (the field the action fills or types into), or, when the focus moved, to another field
// the lock lets the tool change, which is own from then on. It also keeps what the action typed,
// to tell, when the action is done, whether what a field holds is the tool's own text.
type typingLock struct {
	p    *Page
	own  snapshot.NodeKey
	sess *cdp.Session
	obj  runtime.RemoteObjectID
	// before is what own held when the typing began, and known says that was empty or the
	// tool's own text; typed is the text sent since.
	before string
	known  bool
	typed  strings.Builder
}

// lockGuard returns the typing lock of an action that types into own. The field is read once, to
// know what it holds before the action's text.
func (p *Page) lockGuard(ctx context.Context, own snapshot.NodeKey, sess *cdp.Session, obj runtime.RemoteObjectID) *typingLock {
	g := &typingLock{p: p, own: own, sess: sess, obj: obj}
	if obj != "" {
		var info lockInfo
		if err := p.callOn(ctx, sess, obj, jsLockInfo, nil, &info); err == nil && info.Editable {
			g.before, g.known = info.Text, p.knownText(own, info.Text)
		}
	}
	return g
}

// sends notes text the action is about to type.
func (g *typingLock) sends(s string) { g.typed.WriteString(s) }

// check is run before each character.
func (g *typingLock) check(ctx context.Context) error {
	f, err := g.p.lockCheck(ctx, &g.own, lockText)
	if err == nil && f != nil {
		g.done(ctx)
		g.own, g.sess, g.obj = f.key, f.sess, f.obj
		g.before, g.known = f.text, true
	}
	return err
}

// done records what the field typed into last holds now as the tool's own text, when the text
// it held before and the text typed account for it.
func (g *typingLock) done(ctx context.Context) {
	if g.obj == "" {
		return
	}
	if !g.known {
		g.p.forgetText(g.own)
		return
	}
	g.p.noteText(ctx, g.sess, g.obj, g.own, g.before, g.typed.String())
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

// unmarkField forgets that a field (and the element inside it that took the text) holds a typed
// secret: a fill replaced its whole value with plain text. What it holds now is the tool's own
// only once typingLock.done found it so.
func (p *Page) unmarkField(keys ...snapshot.NodeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range keys {
		delete(p.secrets, k)
		delete(p.sd.clean, k)
	}
}

// dropLock refuses a drag that could carry text or a link in a tab under the secret rules: a
// drop lands inside a field's text where the pointer is. src is the element the drag starts on,
// or nil for a press at a viewport point.
func (p *Page) dropLock(ctx context.Context, src *handle, at input.Point) error {
	if on, err := p.lockOn(ctx); !on && err == nil {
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
		"the drag was not started:"+lockWhere+", a drag that could carry text or a link is refused, since its drop could land inside a field that holds the secret.",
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

// pressLock refuses a pointer press at a viewport point that lands on a locked number field, in
// a tab under the secret rules: the field's arrows are part of it, and a press on one steps the
// value, which is an edit of part of it. When the element under the pointer cannot be told, the
// press is refused.
func (p *Page) pressLock(ctx context.Context, at input.Point) error {
	if on, err := p.lockOn(ctx); !on && err == nil {
		return nil
	}
	f, err := p.numberFieldAt(ctx, at)
	if err == nil && f == nil {
		return nil
	}
	if err == nil {
		_, err = p.lockFocused(ctx, f, lockPress)
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fieldLocked("the element under the pointer could not be told" + lockWhere)
}

// numberFieldAt returns the number input under a viewport point, followed into frames, or nil
// when the point is on anything else.
func (p *Page) numberFieldAt(ctx context.Context, at input.Point) (*focusedNode, error) {
	s, local := p.s, at
	no := false
	for depth := 0; depth < 16; depth++ {
		// The hit test takes document coordinates: add the scroll offset.
		sx, sy := 0.0, 0.0
		if lm, err := cdproto.Call(ctx, s, page.GetLayoutMetrics, cdproto.Empty{}); err == nil && lm.CSSLayoutViewport != nil {
			sx, sy = float64(lm.CSSLayoutViewport.PageX), float64(lm.CSSLayoutViewport.PageY)
		}
		res, err := cdproto.Call(ctx, s, dom.GetNodeForLocation, dom.GetNodeForLocationParams{
			X: int64(math.Round(local.X + sx)), Y: int64(math.Round(local.Y + sy)), IncludeUserAgentShadowDOM: &no, IgnorePointerEventsNone: &no,
		})
		if err != nil {
			var pe *cdp.ProtocolError
			if errors.As(err, &pe) && strings.Contains(pe.Message, "No node") {
				return nil, nil
			}
			return nil, err
		}
		d, err := cdproto.Call(ctx, s, dom.DescribeNode, dom.DescribeNodeParams{BackendNodeID: res.BackendNodeID})
		if err != nil {
			return nil, err
		}
		if d.Node == nil {
			return nil, errFocusUnknown
		}
		name := strings.ToUpper(d.Node.NodeName)
		if d.Node.FrameID != "" && (name == "IFRAME" || name == "FRAME") {
			// A frame of another site is a session of its own, with its own coordinates.
			child := p.childSession(s, string(d.Node.FrameID))
			if child == nil {
				return nil, nil
			}
			m, _, err := p.ownerMap(ctx, s, child, false)
			if err != nil {
				return nil, err
			}
			in, ok := m.in(local)
			if !ok {
				return nil, errFocusUnknown
			}
			s, local = child, in
			continue
		}
		if name != "INPUT" || !strings.EqualFold(strings.TrimSpace(attrOf(d.Node.Attributes, "type")), "number") {
			return nil, nil
		}
		frame := string(res.FrameID)
		if frame == "" {
			frame = string(s.TargetID())
		}
		loader, _, found, err := frameDoc(ctx, s, frame)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errFocusUnknown
		}
		k := snapshot.NodeKey{FrameID: frame, LoaderID: loader, Backend: int64(res.BackendNodeID)}
		obj, err := p.resolveNode(ctx, s, k)
		if err != nil {
			return nil, err
		}
		return &focusedNode{sess: s, key: k, obj: obj, pointed: true}, nil
	}
	return nil, errFocusUnknown
}

// attrOf returns an attribute from a node's flat list of names and values.
func attrOf(attrs []string, name string) string {
	for i := 0; i+1 < len(attrs); i += 2 {
		if strings.EqualFold(attrs[i], name) {
			return attrs[i+1]
		}
	}
	return ""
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
