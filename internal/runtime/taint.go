package runtime

import (
	"context"
	"sort"
	"sync"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/network"
	"github.com/reya-ai/reya-browser/internal/vault"
)

// Taint: the sites on which code the agent wrote has run in this session (see guard.go).
//
// A site is tainted when
//   - the agent runs eval in a tab: every site in that tab's frames, and every site of the tabs
//     linked to it by an opener (their documents are within its script's reach);
//   - a mock or modify route answers a request: the request's site, and every site in the frames
//     of the tab that made it (a mocked script runs inside the page that included it).
//
// When the sites cannot be told (a frame tree that cannot be read, a request no tab claims),
// every site open in the session is tainted, and if even those cannot be read, everything is.
//
// The taint lasts as long as the session's runtime, across navigations, reloads and browser
// restarts: code the agent placed can outlive its document (a service worker it registered,
// storage a page reads back into script). Residual risk: a session on a long-lived profile
// keeps service workers and storage on disk, so code the agent placed in one session can still
// run in a later session on the same profile, whose taint starts empty. That is not tracked.

type taintSet struct {
	mu    sync.Mutex
	sites map[string]bool
	all   bool // every site: the sites could not be told
}

func (t *taintSet) add(sites map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sites == nil {
		t.sites = map[string]bool{}
	}
	for s := range sites {
		if s != "" {
			t.sites[s] = true
		}
	}
}

func (t *taintSet) setAll() {
	t.mu.Lock()
	t.all = true
	t.mu.Unlock()
}

// hit returns a tainted site among sites ("*" when everything is tainted), or "".
func (t *taintSet) hit(sites map[string]bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.all {
		return "*"
	}
	keys := make([]string, 0, len(sites))
	for s := range sites {
		keys = append(keys, s)
	}
	sort.Strings(keys)
	for _, s := range keys {
		if t.sites[s] {
			return s
		}
	}
	return ""
}

func (t *taintSet) empty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.all && len(t.sites) == 0
}

// linkedSites returns the sites of a tab's frames and of the frames of every tab linked to it
// by an opener. ok is false when any of them could not be read.
func (b *Browser) linkedSites(ctx context.Context, tab string) (map[string]bool, bool) {
	groups := b.openerGroups()
	g, known := groups[tab]
	if !known {
		return nil, false
	}
	out := map[string]bool{}
	for t, gt := range groups {
		if gt != g {
			continue
		}
		sites, ok := b.tabSites(ctx, t)
		if !ok {
			return nil, false
		}
		for s := range sites {
			out[s] = true
		}
	}
	return out, true
}

// taintOpen taints every site open in the session. A tab whose frames cannot be read counts
// with its address and its out-of-process frames (cross-site frames run out of process); when
// even that cannot be told, everything is tainted.
func (b *Browser) taintOpen(ctx context.Context) {
	all := map[string]bool{}
	for _, t := range b.Tabs.List().Tabs {
		sites, ok := b.tabSites(ctx, t.ID)
		if !ok {
			s, sok := frameSite(t.URL, t.URL, true, t.Opener != nil)
			if !sok {
				b.rt.taint.setAll()
				return
			}
			sites = map[string]bool{s: true}
			for _, info := range b.inst.Targets.Targets() {
				if info.Type == "iframe" && tabOf(b.inst.Targets, b.Tabs, info, 0) == t.ID {
					fs, fok := frameSite(info.URL, info.URL, false, false)
					if !fok {
						b.rt.taint.setAll()
						return
					}
					sites[fs] = true
				}
			}
		}
		for s := range sites {
			all[s] = true
		}
	}
	b.rt.taint.add(all)
}

// TaintEval records that the agent is about to run script in a tab ("" means the active tab).
// Call it after the evaluate guard passed and before the script runs.
func (b *Browser) TaintEval(ctx context.Context, tab string) {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	sites, ok := b.linkedSites(ctx, tab)
	if !ok {
		b.taintOpen(ctx)
		return
	}
	b.rt.taint.add(sites)
}

// beforeChange is the request router's hook for mock and modify rules. While a page of the
// session holds a secret, no rule may change a request of a tab that can reach that page, or
// of that page's site: the request fails instead (when unsure, too). Otherwise the change is
// allowed and taints the request's site and the sites of the tab that made it.
func (rt *Session) beforeChange(ctx context.Context, c network.Change) bool {
	reqSite, reqOK := siteOf(c.URL)
	b := rt.current()
	if b == nil {
		return false // between browsers (a restart): nothing can be checked, so nothing changes
	}
	if c.Tab == "" && c.TargetID != "" {
		// The target was attached before its tab was known.
		if info, ok := b.inst.Targets.Get(c.TargetID); ok {
			c.Tab = tabOf(b.inst.Targets, b.Tabs, info, 0)
		}
	}
	known := c.Tab != "" && c.Tab != "sw"
	if known {
		if _, err := b.Tabs.Target(c.Tab); err != nil {
			known = false
		}
	}
	if holders := b.secretHolders(ctx); len(holders) > 0 || !rt.carried.empty() {
		if !known || !reqOK {
			return false
		}
		r := b.reacher(ctx)
		if b.reachesCarried(ctx, c.Tab) || rt.carried.hit(map[string]bool{reqSite: true}) != "" {
			return false
		}
		for _, h := range holders {
			if r.reaches(c.Tab, h) {
				return false
			}
			hs, ok := r.sitesOf(h)
			if !ok || hs[reqSite] {
				return false
			}
		}
	}
	if reqOK {
		rt.taint.add(map[string]bool{reqSite: true})
	} else {
		b.taintOpen(ctx) // the request's own site cannot be told
	}
	if !known {
		b.taintOpen(ctx)
		return true
	}
	sites, ok := b.tabSites(ctx, c.Tab)
	if !ok {
		b.taintOpen(ctx)
		return true
	}
	rt.taint.add(sites)
	return true
}

// RouteGuard refuses a route that mocks or modifies responses while a page of the session holds
// a secret: the content it serves could be script that reads the value.
func (b *Browser) RouteGuard(ctx context.Context) error {
	if len(b.secretHolders(ctx)) == 0 && b.rt.carried.empty() {
		return nil
	}
	return action.New(vault.CodeEvaluateBlocked,
		"a page of this session holds a secret, so routes that mock or modify requests are refused until it is submitted or left",
		"Finish with the page that holds the secret first (submit the form or navigate away); block-only routes are still allowed.")
}

// secretGuard refuses a secret for a field of tab whose frame chain is origins (the field's own
// frame first; nil when not known) when one of those sites, or a site of a tab linked to tab,
// is tainted.
func (b *Browser) secretGuard(ctx context.Context, tab string, origins []string) error {
	if b.rt.taint.empty() {
		return nil
	}
	sites := map[string]bool{}
	for _, o := range origins {
		s, ok := siteOf(o)
		if !ok {
			return action.SecretDocumentScripted("")
		}
		sites[s] = true
	}
	linked, ok := b.linkedSites(ctx, tab)
	if !ok {
		return action.SecretDocumentScripted("")
	}
	for s := range linked {
		sites[s] = true
	}
	switch hit := b.rt.taint.hit(sites); hit {
	case "":
		return nil
	case "*":
		return action.SecretDocumentScripted("")
	default:
		return action.SecretDocumentScripted(hit)
	}
}

// Secrets across a browser restart. When the session's browser is replaced (it crashed and was
// restarted), the pages that held a secret are gone, and so is the page engine's record of
// them, but a restored or reloaded page of the same site could still show the value (form
// restore, autofill, or the site's own storage). The sites that held a secret when the old
// browser went away are carried over: until the session ends, every tab that can reach one of
// them is guarded as if it held a secret (no eval, raw reads or response-changing routes).

// heldRec records a secret typed into a tab: the sites of the field's frame chain, and the
// tab's main document at the time ("" when not known).
type heldRec struct {
	loader string
	sites  map[string]bool
}

// recordHeld notes that a secret is being typed into a field of tab whose frame chain is
// origins.
func (b *Browser) recordHeld(tab string, origins []string) {
	sites := map[string]bool{}
	for _, o := range origins {
		if s, ok := siteOf(o); ok {
			sites[s] = true
		}
	}
	l := b.knownLoader(tab)
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if b.guard.held == nil {
		b.guard.held = map[string][]heldRec{}
	}
	recs := append(b.guard.held[tab], heldRec{loader: l, sites: sites})
	if len(recs) > maxDocs {
		recs = recs[len(recs)-maxDocs:]
	}
	b.guard.held[tab] = recs
}

// heldSites returns the sites whose documents still held a secret as last seen, without asking
// the browser (it may be gone). A record whose document is not known counts.
func (b *Browser) heldSites() (map[string]bool, bool) {
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	out := map[string]bool{}
	unknown := false
	for tab, recs := range b.guard.held {
		d := b.guard.tabs[tab]
		for _, r := range recs {
			if r.loader != "" && d != nil && d.loader != "" && d.loader != r.loader {
				continue // that document was left
			}
			if len(r.sites) == 0 {
				unknown = true
			}
			for s := range r.sites {
				out[s] = true
			}
		}
	}
	return out, unknown
}

// carryHeld moves what the old browser held into the session's carried set.
func (rt *Session) carryHeld(old *Browser) {
	sites, unknown := old.heldSites()
	if unknown {
		rt.carried.setAll()
	}
	rt.carried.add(sites)
}

// reachesCarried reports whether tab, or a tab linked to it by an opener, is on a site carried
// over from an earlier browser of the session. Unsure means yes.
func (b *Browser) reachesCarried(ctx context.Context, tab string) bool {
	if b.rt.carried.empty() {
		return false
	}
	sites, ok := b.linkedSites(ctx, tab)
	return !ok || b.rt.carried.hit(sites) != ""
}
