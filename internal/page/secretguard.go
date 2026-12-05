package page

import (
	"context"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// A secret is authorised for a field in one document of one frame, whose
// frame chain had certain origins. Input goes to whatever has focus when it
// arrives, so before each piece of a value that holds a secret is sent, one
// call into the field's own document checks that the field still has the
// focus, that the document is the one authorised (the call fails outright
// once that document is gone, and its time origin is compared too), and
// that the origin chain read inside it is unchanged.
//
// What remains: the check and the input are two messages. A page script
// that runs between them (a timer, or the browser committing a navigation
// that was already under way) can still move focus or replace the
// document. The window is one round trip, not the whole action.

// secretPin is what a secret was authorised against, and where it is going
// now: the field itself, or, in a one-time-code widget that moves the focus
// on by itself, the code box after it.
type secretPin struct {
	h      *handle
	chain  []string
	origin float64
	// cur is the element receiving characters now (h until the focus moves
	// on to a code box); boxes are the code boxes the focus moved on to.
	cur   *handle
	boxes []*handle
	// total is how many characters the whole value has: a code-box group
	// may not have more slots than that.
	total int
	// typed are the secret's characters sent so far, and elemStart where
	// those cur received begin: the fragments a page could echo (see sent).
	typed     []rune
	elemStart int
	// boxMode says the secret is a one-time code typed into a row of
	// single-character boxes: the field it starts in must be such a box too.
	boxMode bool
}

// jsPinField reads the field document's identity: its origin chain
// (innermost first) and its time origin, which differs for every document.
const jsPinField = `function(){var w=this.ownerDocument&&this.ownerDocument.defaultView;if(!w)return null;
return {chain:[w.location.origin].concat(Array.prototype.slice.call(w.location.ancestorOrigins||[])),t0:w.performance.timeOrigin}}`

// jsCheckPin says why the field is no longer where the secret may go, or
// "" when it still is: same document, same origin chain, focus on it (or
// inside it, for a wrapper). inBoxes says the secret is a one-time code
// typed into code boxes: the element must then be a code box of a valid
// group, checked before every character (the first box too).
//
// A code box is an enabled, writable text-like input (text, tel, number,
// password) whose length limit is 1 right now. Its group is the inputs
// beside it: its siblings, or, when each box is wrapped on its own, the inputs
// of its wrapper's siblings. A group is valid with exactly as many boxes as
// the code has characters, 4 to 8, all code boxes of the same type. The focus
// may move on only from a box of a valid group to another box of the same
// group in the same document.
const jsCheckPin = `function(chain,t0,total,inBoxes){var el=this,doc=el.ownerDocument,w=doc&&doc.defaultView;
if(!w||!el.isConnected)return 'the field was removed from the page';
if(w.performance.timeOrigin!==t0)return 'the field is in another document now';
var c=[w.location.origin].concat(Array.prototype.slice.call(w.location.ancestorOrigins||[]));
if(c.join(' ')!==chain.join(' '))return 'the frame chain has other origins now';
function box(e){if(!e||e.tagName!=='INPUT'||e.disabled||e.readOnly)return false;
var t=(e.getAttribute('type')||'text').toLowerCase();if(['text','tel','number','password'].indexOf(t)<0)return false;
return e.maxLength===1}
function group(e){var p=e.parentElement;if(!p)return [];var own=[],i,k;
for(i=0;i<p.children.length;i++)if(p.children[i].tagName==='INPUT')own.push(p.children[i]);
if(own.length>1||!p.parentElement)return own;
var g=[],q=p.parentElement;for(i=0;i<q.children.length;i++){var ch=q.children[i];
if(ch.tagName==='INPUT'){g.push(ch);continue}
var ins=ch.querySelectorAll('input');if(ins.length===1&&ins[0].parentElement===ch)g.push(ins[0])}
return g}
function valid(e){if(!box(e)||total<4||total>8)return false;var g=group(e);if(g.length!==total||g.indexOf(e)<0)return false;
var t=e.type;for(var i=0;i<g.length;i++){if(!box(g[i])||g[i].type!==t)return false}
return true}
if(inBoxes&&!valid(el))return 'the field is not one of a row of single-character boxes, one for each character of the code';
if(!doc.hasFocus())return 'the focus left the field\'s frame';
function here(n){for(;;){var r=n.getRootNode();if(r.activeElement!==n)return false;if(r===doc)return true;n=r.host;if(!n)return false}}
var a=doc.activeElement;
if(here(el)||(a&&(a===el||el.contains(a))))return '';
var d=a;while(d&&d.shadowRoot&&d.shadowRoot.activeElement)d=d.shadowRoot.activeElement;
if(d&&el.contains(d))return '';
if(inBoxes&&d&&d===a&&d.ownerDocument===doc&&valid(el)&&valid(d)&&group(el).indexOf(d)>=0)return 'next-box';
return 'the focus moved to another element'}`

// jsActiveOf returns the element that has the focus in this element's
// document.
const jsActiveOf = `function(){return this.ownerDocument.activeElement}`

// jsBoxesHold checks, without reading any value out, that this element and
// the code boxes after it hold expect between them.
const jsBoxesHold = `function(expect){var v=this.value||'';for(var i=1;i<arguments.length;i++)v+=arguments[i].value||'';return v===expect}`

// pinSecret records the field's document and origin chain at the moment a
// secret is authorised for it. origins are the origins the authorisation
// used; their first entry must be the field document's own origin.
func (p *Page) pinSecret(ctx context.Context, h *handle, origins []string) (*secretPin, error) {
	var res *struct {
		Chain []string `json:"chain"`
		T0    float64  `json:"t0"`
	}
	if err := p.callOn(ctx, h.sess, h.obj, jsPinField, nil, &res); err != nil || res == nil || len(res.Chain) == 0 {
		return nil, secretTargetChanged("the field's document could not be read")
	}
	if len(origins) > 0 && res.Chain[0] != "null" && res.Chain[0] != origins[0] {
		return nil, secretTargetChanged("the field's frame is not on the origin the secret was checked against")
	}
	return &secretPin{h: h, cur: h, chain: res.Chain, origin: res.T0}, nil
}

// check refuses when the field is no longer the authorised target. The
// focus may move on by itself only from one code box to another of the same
// group (see jsCheckPin), in the same document. That box then receives the
// rest, is checked the same way (still a code box of a valid group, before
// every character), and is remembered as holding part of the secret for the
// life of its document.
func (sp *secretPin) check(ctx context.Context, p *Page) error {
	if sp == nil {
		return nil
	}
	var why string
	if err := p.callOn(ctx, sp.cur.sess, sp.cur.obj, jsCheckPin, []any{sp.chain, sp.origin, sp.total, sp.boxMode}, &why); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return secretTargetChanged("the field's document is gone (the frame navigated)")
	}
	switch why {
	case "":
		return nil
	case "next-box":
		res, err := p.callOnRaw(ctx, sp.cur.sess, sp.cur.obj, jsActiveOf, nil, false)
		if err != nil || res == nil || res.ObjectID == "" {
			return secretTargetChanged("the focus moved to another element")
		}
		nh, err := p.handleForObject(ctx, sp.cur.sess, sp.cur.key.FrameID, res.ObjectID)
		if err != nil || nh.key.Doc() != sp.h.key.Doc() {
			return secretTargetChanged("the focus moved to another element")
		}
		p.mu.Lock()
		p.secrets[nh.key] = true
		p.mu.Unlock()
		if err := p.noteSecretField(ctx, nh); err != nil {
			return err
		}
		sp.cur = nh
		sp.boxes = append(sp.boxes, nh)
		sp.elemStart = len(sp.typed)
		return nil
	}
	return secretTargetChanged(why)
}

// sentAll records that the whole of text went to the field at once.
func (sp *secretPin) sentAll(p *Page, text string) {
	if sp == nil {
		return
	}
	sp.typed = append(sp.typed, []rune(text)...)
	p.rememberFragment(string(sp.typed))
}

// sent records that one more character of the secret went to the element
// receiving it now. The page could show what an element holds, or what the
// fields hold together, anywhere (a site's own script may echo a code box,
// or a secret may stop part-way): the running prefix and the element's own
// part, once three characters or longer, are scrubbed from everything
// returned (in memory only, for the page's life), after the output masker
// had the text whole. The element itself is masked by node.
func (sp *secretPin) sent(p *Page, r rune) {
	if sp == nil {
		return
	}
	sp.typed = append(sp.typed, r)
	p.rememberFragment(string(sp.typed))
	if sp.elemStart > 0 {
		p.rememberFragment(string(sp.typed[sp.elemStart:]))
	}
}

// setTotal tells the pin how many characters the whole value has.
func (sp *secretPin) setTotal(n int) {
	if sp != nil {
		sp.total = n
	}
}

// split reports whether the secret went on into code boxes after the field.
func (sp *secretPin) split() bool { return sp != nil && len(sp.boxes) > 0 }

// holds checks, without reading the value out, that the field and the code
// boxes the secret went on to hold expect between them.
func (sp *secretPin) holds(ctx context.Context, p *Page, expect string) (bool, error) {
	args := []any{expect}
	for _, b := range sp.boxes {
		args = append(args, b.obj)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		var ok bool
		err := p.callOn(ctx, sp.h.sess, sp.h.obj, jsBoxesHold, args, &ok)
		if err != nil || ok || time.Now().After(deadline) {
			return ok, err
		}
		if !sleep(ctx, 25*time.Millisecond) {
			return false, nil
		}
	}
}

func secretTargetChanged(why string) *action.Error {
	hint := "Nothing more was typed. Check the page again (take a snapshot), then retry on the field you mean."
	if why == "the focus moved to another element" || strings.HasPrefix(why, "the field is not one of a row") {
		// Retrying the same fill on the same page stops the same way.
		hint = "Nothing more was typed. The page moved the focus while the secret was typed, and the same fill will stop " +
			"the same way: take a snapshot; if focus went to an unrelated field, this page does not take the secret by " +
			"typing, so stop and tell the user instead of retrying."
	}
	return action.New(vault.CodeTargetChanged, "the secret was not typed further: "+why+".", hint)
}
