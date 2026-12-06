package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Two rules keep a secret away from code the agent wrote.
//
// The evaluate guard: no caller-supplied script runs on a tab that is on, or can reach, a site a
// secret was typed on in this session or an earlier session of its kept profile (the site rule,
// typed.go; secrets.eval_guard = document narrows it to the next paragraph). Script could read
// the value back in a form no masker recognises (reversed, sliced, encoded, or sent elsewhere),
// from the field or from wherever the site kept it. Besides, while any tab of the session holds
// a secret, no raw page text is read on any tab that can reach that tab's documents (ReadGuard,
// see reach.go), and with secrets.eval_guard = document that is also the whole of the rule for
// script.
//
// Taint (taint.go): a site on which the agent ran script (eval) or served content it wrote (a
// mock or modify route) is tainted for the rest of the session, and no secret is typed into a
// field on a tainted site or into a tab that can reach one. Code the agent placed there could
// copy the value into the title, the page text or a request, transformed past the masker, and
// it can outlive the document it ran in (a listener on a restored page, a service worker, code
// a page loads back from storage), so neither navigation nor reload clears the taint; only
// cleaning the site does (scripted.go, secrets.scripted_sites).
//
// Secrets typed into fields are tracked by the page engine per document and per history entry
// (Page.HoldsSecret).
// Prompt answers are typed by the runtime, not the page engine, so the guard records those
// itself, by the main frame's loader id. Same-document navigations keep a loader id, and a
// document restored from the back-forward cache comes back with its own.

// tabDoc follows the documents of one tab: the main frame's loader id, and which documents
// received a prompt answer holding a secret.
type tabDoc struct {
	tgt    *targets.Target
	remove func()
	loader string // the main frame's loader id as last seen; "" not known yet

	prompts       []string // loaders that received a secret prompt answer
	promptPending bool     // a secret answer went to a document whose loader was not known
}

// maxDocs bounds the loaders remembered per tab; the browser keeps fewer pages than this in its
// back-forward cache.
const maxDocs = 32

type evalGuard struct {
	mu   sync.Mutex
	tabs map[string]*tabDoc
	held map[string][]heldRec // secrets typed, per tab (see carryHeld)
}

func remember(list []string, loader string) []string {
	if slices.Contains(list, loader) {
		return list
	}
	list = append(list, loader)
	if len(list) > maxDocs {
		list = list[len(list)-maxDocs:]
	}
	return list
}

// watch returns the document record of a tab, following its main frame's navigations from the
// first call on.
func (b *Browser) watch(tab string) (*tabDoc, error) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, err
	}
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	if d != nil && d.tgt == tg {
		b.guard.mu.Unlock()
		return d, nil
	}
	b.guard.mu.Unlock()

	nd := &tabDoc{tgt: tg}
	remove := tg.Session().OnEvent("Page.frameNavigated", func(ev cdp.Event) {
		var e struct {
			Frame struct {
				ParentID string `json:"parentId"`
				LoaderID string `json:"loaderId"`
			} `json:"frame"`
		}
		if json.Unmarshal(ev.Params, &e) != nil || e.Frame.ParentID != "" || e.Frame.LoaderID == "" {
			return
		}
		b.guard.mu.Lock()
		nd.loader = e.Frame.LoaderID
		b.guard.mu.Unlock()
	})
	b.guard.mu.Lock()
	if b.guard.tabs == nil {
		b.guard.tabs = map[string]*tabDoc{}
	}
	cur := b.guard.tabs[tab]
	if cur != nil && cur.tgt == tg {
		b.guard.mu.Unlock()
		remove()
		return cur, nil
	}
	if cur != nil && cur.remove != nil {
		defer cur.remove() // the tab has another target now: its documents are gone
	}
	nd.remove = remove
	b.guard.tabs[tab] = nd
	b.guard.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = b.mainLoader(ctx, tab)
	}()
	return nd, nil
}

// mainLoader returns the loader id of a tab's main frame: it changes with every new document,
// stays the same across same-document navigations, and comes back with a document restored from
// the back-forward cache.
func (b *Browser) mainLoader(ctx context.Context, tab string) (string, error) {
	d, err := b.watch(tab)
	if err != nil {
		return "", err
	}
	b.guard.mu.Lock()
	l := d.loader
	b.guard.mu.Unlock()
	if l != "" {
		return l, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var res struct {
		FrameTree struct {
			Frame struct {
				LoaderID string `json:"loaderId"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := d.tgt.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
		return "", err
	}
	if res.FrameTree.Frame.LoaderID == "" {
		return "", fmt.Errorf("no loader id")
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if d.loader == "" { // a navigation seen meanwhile is newer
		d.loader = res.FrameTree.Frame.LoaderID
	}
	return d.loader, nil
}

// knownLoader returns the main loader last seen for a tab without asking the page (which cannot
// answer while a dialog is open).
func (b *Browser) knownLoader(tab string) string {
	d, err := b.watch(tab)
	if err != nil {
		return ""
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	return d.loader
}

// markPrompt records that a prompt on tab is being answered with a secret, in the document that
// is current now. The page cannot be asked while the prompt is open; when its loader was not
// seen yet, the next check takes the document current then.
func (b *Browser) markPrompt(tab string, frames []string) {
	b.recordHeld(tab, frames)
	// The page may copy the answer into a field, which a reload or a history traversal back
	// to this entry would fill again: the entry counts as holding a secret, as a field's does.
	// The browser answers this, not the blocked page. If it cannot, the loader record below
	// still guards the document itself.
	if p, _, err := b.Page(tab); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = p.NoteSecretEntry(ctx)
		cancel()
	}
	l := b.knownLoader(tab)
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	d := b.guard.tabs[tab]
	if d == nil {
		d = &tabDoc{}
		if b.guard.tabs == nil {
			b.guard.tabs = map[string]*tabDoc{}
		}
		b.guard.tabs[tab] = d
	}
	if l == "" {
		d.promptPending = true
		return
	}
	d.prompts = remember(d.prompts, l)
}

// promptHeld reports whether a tab's current document holds a prompt answer with a secret.
// Unsure means yes.
func (b *Browser) promptHeld(ctx context.Context, tab string) bool {
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	if d == nil || len(d.prompts) == 0 && !d.promptPending {
		b.guard.mu.Unlock()
		return false
	}
	b.guard.mu.Unlock()
	var l string
	if b.Tabs.Blocked(tab) != nil {
		l = b.knownLoader(tab) // a dialog is open: the page cannot be asked
	} else if cur, err := b.mainLoader(ctx, tab); err == nil {
		l = cur
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if l == "" {
		return true
	}
	if d.promptPending && b.Tabs.Blocked(tab) == nil {
		d.prompts, d.promptPending = remember(d.prompts, l), false
	}
	return d.promptPending || slices.Contains(d.prompts, l)
}

// secretHolders returns the tabs of the session whose current documents hold a secret: a field
// a secret was typed into (or the history entry it was typed in, which a reload or history
// traversal fills again, see Page.HoldsSecret), or a prompt answer with one.
func (b *Browser) secretHolders(ctx context.Context) []string {
	type entry struct {
		tab string
		p   *page.Page
	}
	b.mu.Lock()
	var pages []entry
	for tab, e := range b.pages {
		if tg, err := b.Tabs.Target(tab); err == nil && tg == e.tgt {
			pages = append(pages, entry{tab, e.p})
		}
	}
	b.mu.Unlock()
	var holders []string
	seen := map[string]bool{}
	for _, e := range pages {
		// Asked outside b.mu: a tab that showed a page a secret was typed in reads its history.
		if e.p.HoldsSecret(ctx) {
			holders = append(holders, e.tab)
			seen[e.tab] = true
		}
	}
	b.guard.mu.Lock()
	var tabs []string
	for tab := range b.guard.tabs {
		tabs = append(tabs, tab)
	}
	b.guard.mu.Unlock()
	for _, tab := range tabs {
		if _, err := b.Tabs.Target(tab); err != nil {
			b.forget(tab)
			continue
		}
		if !seen[tab] && b.promptHeld(ctx, tab) {
			holders = append(holders, tab)
		}
	}
	return holders
}

// forget drops the record of a tab that closed.
func (b *Browser) forget(tab string) {
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	delete(b.guard.tabs, tab)
	b.guard.mu.Unlock()
	if d != nil && d.remove != nil {
		d.remove()
	}
}

func evaluateBlocked(here, siteRule bool) error {
	if siteRule {
		// Script stays refused on the site for the session (typed.go); this is the read tool's
		// narrower rule.
		if here {
			return action.New(vault.CodeEvaluateBlocked,
				"a field on this page holds a secret, so raw reads of the page are refused on this tab until it shows another page",
				"Use snapshot to look at the page meanwhile, and act with refs, click or fill; read works again once the tab shows another page.")
		}
		return action.New(vault.CodeEvaluateBlocked,
			"another tab of this session holds a secret, and this tab can reach that page (it opened it, was opened by it, or is on the same site), so raw reads of the page are refused here",
			"Use snapshot to look at this page meanwhile; read works again once that tab shows another page.")
	}
	if here {
		return action.New(vault.CodeEvaluateBlocked,
			"a field on this page holds a secret, so scripts and raw reads are refused on this tab until it loads another page",
			"Submit the form or navigate away first; to look at the page meanwhile, use snapshot, and act with click or fill.")
	}
	return action.New(vault.CodeEvaluateBlocked,
		"another tab of this session holds a secret, and this tab can reach that page (it opened it, was opened by it, or is on the same site), so scripts and raw reads are refused here",
		"Submit the form or leave that page first; to look at this page meanwhile, use snapshot, and act with click or fill.")
}

// guardReadTimeout bounds reading one tab's frames for the evaluate guard. A tab whose frames
// cannot be read counts as reaching the secret, so a short budget would refuse script on an
// unrelated tab whenever a renderer is slow to answer, as on a loaded machine. Nothing waits on
// the guard while holding a request, so it can afford to wait longer than frameReadTimeout.
const guardReadTimeout = 10 * time.Second

// EvaluateGuard refuses caller-supplied script on a tab ("" means the active tab), and the
// selectors that test what elements hold (see page.Options.ScriptGuard). With the site rule (the
// default, typed.go) that is every tab on, or reaching, a site a secret was typed on in this
// session or an earlier session of its kept profile; in every mode it is also every tab that can
// reach a document or history entry holding a secret (ReadGuard).
func (b *Browser) EvaluateGuard(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	if _, err := b.Tabs.Target(tab); err != nil {
		b.forget(tab)
		return nil // the caller reports the missing tab
	}
	if b.rt.svc.siteRule() {
		if err := b.typedGuard(ctx, tab); err != nil {
			return err
		}
	}
	return b.ReadGuard(ctx, tab)
}

// ReadGuard refuses raw reads of page text (the read tool) on a tab ("" means the active tab)
// that can reach a document holding a secret: a field a secret is in now, the history entry it
// was typed in, a prompt answer, or a site carried over from an earlier browser of the session.
// It is narrower than EvaluateGuard: what read returns is masked whole, and the agent cannot
// make the page transform it.
func (b *Browser) ReadGuard(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	if _, err := b.Tabs.Target(tab); err != nil {
		b.forget(tab)
		return nil // the caller reports the missing tab
	}
	if b.reachesCarried(ctx, tab) {
		return action.New(vault.CodeEvaluateBlocked,
			"a page of this site held a secret when the session's browser went away, and this tab can reach that site, so scripts and raw reads are refused here for the rest of the session",
			"Use snapshot to look at the page and click or fill to act; for scripts, use a new session.")
	}
	holders := b.secretHolders(ctx)
	if len(holders) == 0 {
		return nil
	}
	r := b.reacherWithin(ctx, guardReadTimeout)
	for _, h := range holders {
		if r.reaches(tab, h) {
			return evaluateBlocked(h == tab, b.rt.svc.siteRule())
		}
	}
	return nil
}
