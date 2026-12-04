package page

import (
	"context"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/vault"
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

// secretPin is what a secret was authorised against.
type secretPin struct {
	h      *handle
	chain  []string
	origin float64
}

// jsPinField reads the field document's identity: its origin chain
// (innermost first) and its time origin, which differs for every document.
const jsPinField = `function(){var w=this.ownerDocument&&this.ownerDocument.defaultView;if(!w)return null;
return {chain:[w.location.origin].concat(Array.prototype.slice.call(w.location.ancestorOrigins||[])),t0:w.performance.timeOrigin}}`

// jsCheckPin says why the field is no longer where the secret may go, or
// "" when it still is: same document, same origin chain, focus on it (or
// inside it, for a wrapper).
const jsCheckPin = `function(chain,t0){var el=this,doc=el.ownerDocument,w=doc&&doc.defaultView;
if(!w||!el.isConnected)return 'the field was removed from the page';
if(w.performance.timeOrigin!==t0)return 'the field is in another document now';
var c=[w.location.origin].concat(Array.prototype.slice.call(w.location.ancestorOrigins||[]));
if(c.join(' ')!==chain.join(' '))return 'the frame chain has other origins now';
if(!doc.hasFocus())return 'the focus left the field\'s frame';
function here(n){for(;;){var r=n.getRootNode();if(r.activeElement!==n)return false;if(r===doc)return true;n=r.host;if(!n)return false}}
var a=doc.activeElement;
if(here(el)||(a&&(a===el||el.contains(a))))return '';
var d=a;while(d&&d.shadowRoot&&d.shadowRoot.activeElement)d=d.shadowRoot.activeElement;
if(d&&el.contains(d))return '';
return 'the focus moved to another element'}`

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
	return &secretPin{h: h, chain: res.Chain, origin: res.T0}, nil
}

// check refuses when the field is no longer the authorised target.
func (sp *secretPin) check(ctx context.Context, p *Page) error {
	if sp == nil {
		return nil
	}
	var why string
	if err := p.callOn(ctx, sp.h.sess, sp.h.obj, jsCheckPin, []any{sp.chain, sp.origin}, &why); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return secretTargetChanged("the field's document is gone (the frame navigated)")
	}
	if why != "" {
		return secretTargetChanged(why)
	}
	return nil
}

func secretTargetChanged(why string) *action.Error {
	return action.New(vault.CodeTargetChanged, "the secret was not typed further: "+why+".",
		"Nothing more was typed. Check the page again (take a snapshot), then retry on the field you mean.")
}
