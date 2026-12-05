package page

import (
	"context"
	"slices"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// Documents that hold a secret. A secret typed into a field stays in that
// field's document until the document goes away: its frame navigates, the
// frame is removed, or the frame's session ends. When the top-level page
// navigates, every such document leaves the page; a back-forward cache
// restore brings them back, since the restored page still has the values.

// secretDocs tracks the documents of this page a secret was typed into.
type secretDocs struct {
	live   map[snapshot.DocKey]*cdp.Session // documents in the page now
	parked map[string][]secretDoc           // by top-level loader: documents of a page in the back-forward cache
	order  []string                         // parked loaders, oldest first
	hooked map[*cdp.Session]bool
	sig    chan struct{} // closed on the next change
	// mainLoader is the top-level document's loader, as last seen.
	mainLoader string
}

// maxParked bounds the pages remembered for a restore; the browser keeps
// fewer than this in its back-forward cache.
const maxParked = 16

type secretDoc struct {
	key  snapshot.DocKey
	sess *cdp.Session
}

func newSecretDocs() secretDocs {
	return secretDocs{live: map[snapshot.DocKey]*cdp.Session{}, parked: map[string][]secretDoc{},
		hooked: map[*cdp.Session]bool{}, sig: make(chan struct{})}
}

// HoldsSecret reports whether a document now in the page has a field a
// secret was typed into (by Fill or Type with a secret segment).
func (p *Page) HoldsSecret() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sd.live) > 0
}

// SecretChanged returns a channel that is closed the next time the answer
// of HoldsSecret may have changed: a secret was typed into another
// document, or a document holding one left the page (or came back from the
// back-forward cache). Call it again after it fires for the next change.
func (p *Page) SecretChanged() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sd.sig
}

// secretChangedLocked wakes the SecretChanged waiters.
func (p *Page) secretChangedLocked() {
	close(p.sd.sig)
	p.sd.sig = make(chan struct{})
}

// markSecretDoc records that a secret is being typed into a field of the
// document k, reached through s.
func (p *Page) markSecretDoc(ctx context.Context, s *cdp.Session, k snapshot.NodeKey) {
	p.mu.Lock()
	known := p.sd.mainLoader != ""
	p.mu.Unlock()
	if !known {
		// Which top-level document holds it, to bring it back if that
		// document is restored from the back-forward cache.
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		ft, err := cdproto.Call(cctx, p.s, page.GetFrameTree, cdproto.Empty{})
		cancel()
		if err == nil && ft.FrameTree != nil && ft.FrameTree.Frame != nil {
			p.mu.Lock()
			if p.sd.mainLoader == "" {
				p.sd.mainLoader = string(ft.FrameTree.Frame.LoaderID)
			}
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hookSecretLocked(s)
	d := k.Doc()
	if _, ok := p.sd.live[d]; ok {
		return
	}
	p.sd.live[d] = s
	p.secretChangedLocked()
}

// hookSecretLocked follows the document lifecycle of a frame session. The
// page's own session is followed from New.
func (p *Page) hookSecretLocked(s *cdp.Session) {
	if s == nil || p.sd.hooked[s] {
		return
	}
	p.sd.hooked[s] = true
	s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
		var e page.EventFrameNavigated
		if unmarshal(ev.Params, &e) != nil || e.Frame == nil {
			return
		}
		p.secretFrameNavigated(s, string(e.Frame.ID), e.Frame.ParentID == "", string(e.Frame.LoaderID), e.Type == page.NavigationTypeBackForwardCacheRestore)
	})
	s.OnEvent(page.FrameDetached.Method, func(ev cdp.Event) {
		var e page.EventFrameDetached
		if unmarshal(ev.Params, &e) != nil {
			return
		}
		p.secretDrop(func(k snapshot.DocKey, _ *cdp.Session) bool { return k.FrameID == string(e.FrameID) })
	})
	go func() {
		<-s.Done()
		p.secretDrop(func(_ snapshot.DocKey, ds *cdp.Session) bool { return ds == s })
		p.mu.Lock()
		delete(p.sd.hooked, s)
		p.mu.Unlock()
	}()
}

// secretFrameNavigated handles a frame committing a document.
func (p *Page) secretFrameNavigated(s *cdp.Session, frame string, sessionMain bool, loader string, restored bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s == p.s && sessionMain {
		// The whole page changed documents: everything it held leaves with
		// the old one, and comes back if that one is restored.
		old := p.sd.mainLoader
		var gone []secretDoc
		for k, ds := range p.sd.live {
			if k.FrameID == frame && k.LoaderID != "" {
				old = k.LoaderID
			}
			gone = append(gone, secretDoc{k, ds})
		}
		changed := false
		if old != loader && len(gone) > 0 {
			if old != "" {
				p.sd.parked[old] = gone
				p.sd.order = append(p.sd.order, old)
				if len(p.sd.order) > maxParked {
					delete(p.sd.parked, p.sd.order[0])
					p.sd.order = p.sd.order[1:]
				}
			}
			clear(p.sd.live)
			changed = true
		}
		if restored {
			for _, d := range p.sd.parked[loader] {
				p.sd.live[d.key] = d.sess
				changed = true
			}
		}
		delete(p.sd.parked, loader)
		p.sd.order = slices.DeleteFunc(p.sd.order, func(l string) bool { return l == loader })
		p.sd.mainLoader = loader
		if changed {
			p.secretChangedLocked()
		}
		return
	}
	changed := false
	for k := range p.sd.live {
		if k.FrameID == frame && k.LoaderID != loader {
			delete(p.sd.live, k)
			changed = true
		}
	}
	if changed {
		p.secretChangedLocked()
	}
}

// secretDrop forgets the live documents gone matches.
func (p *Page) secretDrop(gone func(snapshot.DocKey, *cdp.Session) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := false
	for k, ds := range p.sd.live {
		if gone(k, ds) {
			delete(p.sd.live, k)
			changed = true
		}
	}
	if changed {
		p.secretChangedLocked()
	}
}

// noteSecretField tells Options.SecretField of a field a secret is about to go into. An error
// means the secret is not to be typed.
func (p *Page) noteSecretField(ctx context.Context, h *handle) error {
	if p.o.SecretField == nil || h == nil {
		return nil
	}
	if err := p.o.SecretField(ctx, h.sess, h.obj); err != nil {
		return action.New(action.CodeTextRefused, "Secret text was not typed: the field could not be left out of the session's DOM recording",
			"Retry; if it keeps failing, the operator can turn the session's DOM recording off.")
	}
	return nil
}
