package page

import (
	"context"
	"errors"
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
//
// A document is not the only place the value lives. When a page that is not
// kept in the back-forward cache is reloaded or reached again through the
// tab's history, the browser loads a new document and puts back what the
// text fields of the old one held (form state restoration), in the top-level
// document and in its frames alike. So the tab also remembers the history
// entries a secret was typed in (and the entries a holding document reached
// by same-document navigation), and counts as holding a secret whenever its
// current entry is one of them, whichever document shows it. An entry is
// forgotten when it leaves the tab's history; reaching the same address by a
// fresh navigation makes a new entry, which holds nothing.

// secretDocs tracks the documents of this page a secret was typed into.
type secretDocs struct {
	live   map[snapshot.DocKey]*cdp.Session // documents in the page now
	parked map[string][]secretDoc           // by top-level loader: documents of a page in the back-forward cache
	order  []string                         // parked loaders, oldest first
	hooked map[*cdp.Session]bool
	sig    chan struct{} // closed on the next change
	// mainLoader is the top-level document's loader, as last seen.
	mainLoader string

	entries []int64     // history entries a secret was typed in (see above), oldest first
	within  []withinNav // same-document navigations of holding documents, not yet matched to entries
	// fresh are the documents that received a secret while the tab's entry held none yet: the
	// browser put nothing back into their fields (see fieldlock.go).
	fresh map[snapshot.DocKey]bool
	// clean are fields known to hold no value the browser put back: a fill replaced their
	// whole value with plain text, or the tool typed into them when they were found unlocked.
	clean map[snapshot.NodeKey]bool
}

// withinNav is a same-document navigation of a document that holds a secret.
type withinNav struct {
	url string // the frame's new address
	sub bool   // a frame below the top-level one
}

// maxEntries bounds the history entries remembered; the browser keeps fewer
// than this in a tab's history.
const maxEntries = 64

// maxParked bounds the pages remembered for a restore; the browser keeps
// fewer than this in its back-forward cache.
const maxParked = 16

type secretDoc struct {
	key  snapshot.DocKey
	sess *cdp.Session
}

func newSecretDocs() secretDocs {
	return secretDocs{live: map[snapshot.DocKey]*cdp.Session{}, parked: map[string][]secretDoc{},
		hooked: map[*cdp.Session]bool{}, sig: make(chan struct{}), fresh: map[snapshot.DocKey]bool{},
		clean: map[snapshot.NodeKey]bool{}}
}

// HoldsSecret reports whether a field of the page may hold a secret typed
// into it (by Fill or Type with a secret segment): a document now in the
// page received one, or the tab shows a history entry one was typed in (a
// reload or a history traversal puts the field's value back). When the
// tab's history cannot be read, the answer is yes.
func (p *Page) HoldsSecret(ctx context.Context) bool {
	p.mu.Lock()
	if len(p.sd.live) > 0 {
		p.mu.Unlock()
		return true
	}
	if len(p.sd.entries) == 0 && len(p.sd.within) == 0 {
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()
	cur, h, err := p.tabHistory(ctx)
	if err != nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sd.live) > 0 {
		return true
	}
	p.resolveWithinLocked(h)
	// Entries no longer in the tab's history cannot come back.
	p.sd.entries = slices.DeleteFunc(p.sd.entries, func(id int64) bool {
		return !slices.ContainsFunc(h, func(e *page.NavigationEntry) bool { return e.ID == id })
	})
	return slices.Contains(p.sd.entries, cur)
}

// tabHistory reads the tab's history: the current entry's id, and every
// entry. The browser answers it, not the page, so it works while a dialog
// is open and nothing of it reaches the page.
func (p *Page) tabHistory(ctx context.Context) (int64, []*page.NavigationEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	h, err := cdproto.Call(ctx, p.s, page.GetNavigationHistory, cdproto.Empty{})
	if err != nil {
		return 0, nil, err
	}
	if h.CurrentIndex < 0 || int(h.CurrentIndex) >= len(h.Entries) || h.Entries[h.CurrentIndex] == nil {
		return 0, nil, errors.New("the tab has no current history entry")
	}
	return h.Entries[h.CurrentIndex].ID, h.Entries, nil
}

// rememberEntryLocked records a history entry a secret was typed in.
func (p *Page) rememberEntryLocked(id int64) {
	if slices.Contains(p.sd.entries, id) {
		return
	}
	p.sd.entries = append(p.sd.entries, id)
	if len(p.sd.entries) > maxEntries {
		p.sd.entries = p.sd.entries[len(p.sd.entries)-maxEntries:]
	}
}

// resolveWithinLocked turns the same-document navigations of holding
// documents into the history entries they made. It needs only the list of
// entries, not which one is current, so it does not matter how much later it
// runs: a top-level navigation's entry has the address it went to, and a
// frame's has the top-level address of an entry a secret was typed in, and
// came after it. An older or later entry with the same address is taken too:
// holding too much only refuses more.
func (p *Page) resolveWithinLocked(h []*page.NavigationEntry) {
	if len(p.sd.within) == 0 {
		return
	}
	urls := map[string]bool{}
	sub := false
	for _, w := range p.sd.within {
		if w.sub {
			sub = true
		} else {
			urls[w.url] = true
		}
	}
	p.sd.within = nil
	var known []*page.NavigationEntry
	for _, e := range h {
		if e != nil && slices.Contains(p.sd.entries, e.ID) {
			known = append(known, e)
		}
	}
	for _, e := range h {
		if e == nil {
			continue
		}
		take := urls[e.URL]
		if sub && !take {
			take = slices.ContainsFunc(known, func(k *page.NavigationEntry) bool { return k.URL == e.URL && e.ID > k.ID })
		}
		if take {
			p.rememberEntryLocked(e.ID)
		}
	}
}

// noteSecretEntry records the tab's current history entry as one a secret
// is typed in. An error means it could not be read, and the secret is not
// to be typed: the guard could not follow the value through a reload.
func (p *Page) noteSecretEntry(ctx context.Context) error {
	_, err := p.noteSecretEntryKnown(ctx)
	return err
}

// noteSecretEntryKnown is noteSecretEntry, and reports whether the entry was
// remembered already.
func (p *Page) noteSecretEntryKnown(ctx context.Context) (bool, error) {
	cur, h, err := p.tabHistory(ctx)
	if err != nil {
		return false, action.SecretRefused("the tab's history could not be read")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resolveWithinLocked(h)
	known := slices.Contains(p.sd.entries, cur)
	p.rememberEntryLocked(cur)
	return known, nil
}

// NoteSecretEntry records that the document the tab shows now received a
// secret some other way than a field of this engine (a prompt answer), so
// that a reload or history traversal back to it counts as holding one too.
func (p *Page) NoteSecretEntry(ctx context.Context) error {
	return p.noteSecretEntry(ctx)
}

// AdoptSecretEntries takes over the history entries old (the page engine
// of the same tab under its previous target) remembers as holding a secret.
// A document old still held counts by its entry: it is gone with its target.
func (p *Page) AdoptSecretEntries(old *Page) {
	if old == nil || old == p {
		return
	}
	old.mu.Lock()
	entries := slices.Clone(old.sd.entries)
	within := slices.Clone(old.sd.within)
	old.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range entries {
		p.rememberEntryLocked(id)
	}
	p.sd.within = append(p.sd.within, within...)
}

// SecretChanged returns a channel that is closed the next time the answer
// of HoldsSecret may have changed: a secret was typed into another
// document, a document holding one left the page (or came back from the
// back-forward cache), or the page committed a document while entries that
// held one are remembered. Call it again after it fires for the next change.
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
// document k, reached through s, and the history entry the tab shows. An
// error means the secret is not to be typed.
func (p *Page) markSecretDoc(ctx context.Context, s *cdp.Session, k snapshot.NodeKey) error {
	entryKnown, err := p.noteSecretEntryKnown(ctx)
	if err != nil {
		return err
	}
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
		return nil
	}
	p.sd.live[d] = s
	if !entryKnown {
		p.sd.fresh[d] = true
	}
	p.secretChangedLocked()
	return nil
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
	s.OnEvent(page.NavigatedWithinDocument.Method, func(ev cdp.Event) {
		var e page.EventNavigatedWithinDocument
		if unmarshal(ev.Params, &e) != nil {
			return
		}
		p.secretWithinDocument(s, string(e.FrameID), e.URL)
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
		if changed || len(p.sd.entries) > 0 || len(p.sd.within) > 0 {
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

// secretWithinDocument handles a same-document navigation (pushState, a
// fragment): when the frame's document holds a secret, the entry it makes
// holds it too, since leaving that entry saves the field's value into it.
// The entry is looked up from the tab's history at once, and again by the
// next HoldsSecret if that has not finished.
func (p *Page) secretWithinDocument(s *cdp.Session, frame, url string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	holding := false
	for k := range p.sd.live {
		if k.FrameID == frame {
			holding = true
			break
		}
	}
	if !holding {
		return
	}
	p.sd.within = append(p.sd.within, withinNav{url: url, sub: s != p.s || frame != string(p.t.ID())})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, h, err := p.tabHistory(ctx); err == nil {
			p.mu.Lock()
			p.resolveWithinLocked(h)
			p.mu.Unlock()
		}
	}()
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
