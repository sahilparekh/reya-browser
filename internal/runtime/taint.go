package runtime

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/vault"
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
// The taint lasts across navigations, reloads and browser restarts: code the agent placed can
// outlive its document (a service worker it registered, storage a page reads back into script).
// With secrets.scripted_sites auto or refuse it is also kept beside a kept profile, whose
// service workers and storage outlive the session, and loaded by the profile's next session; in
// auto mode a site's marks go once the site was cleaned (scripted.go). With off it lasts as long
// as the session.

type taintSet struct {
	mu      sync.Mutex
	sites   map[string]bool
	origins map[string]map[string]bool // per site: the web origins seen on it when it was marked
	all     bool                       // every site: the sites could not be told
	// keys are, per marked site, the storage keys its frames used when it was marked: a frame of
	// the site under another top-level site stores under a key partitioned by that site, which
	// wiping the site's origins does not reach.
	keys map[string]map[string]bool
	// why says, per site and for all ("*"), what marked it last in this session (not stored).
	why map[string]string
	// changed, if set, is called (outside the lock) after the set gained or lost a mark.
	changed func()
}

func (t *taintSet) add(sites map[string]bool) {
	t.addWhy(sites, nil, "")
}

// addOrigins marks sites and remembers origins (web origins, each on one of the sites or on
// another site, which is then marked too).
func (t *taintSet) addOrigins(sites map[string]bool, origins []string) {
	t.addWhy(sites, origins, "")
}

// addWhy is addOrigins that records why the sites were marked.
func (t *taintSet) addWhy(sites map[string]bool, origins []string, why string) {
	t.mu.Lock()
	if t.sites == nil {
		t.sites = map[string]bool{}
		t.origins = map[string]map[string]bool{}
	}
	if t.why == nil {
		t.why = map[string]string{}
	}
	grew := false
	for s := range sites {
		if s != "" && !t.sites[s] {
			t.sites[s], grew = true, true
		}
		if s != "" && why != "" {
			t.why[s] = why
		}
	}
	for _, o := range origins {
		s, ok := siteOf(o)
		if !ok || !webAddress(o) {
			continue
		}
		if n := originOf(o); n != "" {
			o = n // one spelling, as stored and compared
		}
		if !t.sites[s] {
			t.sites[s], grew = true, true
		}
		if why != "" {
			t.why[s] = why
		}
		if t.origins[s] == nil {
			t.origins[s] = map[string]bool{}
		}
		if !t.origins[s][o] {
			t.origins[s][o], grew = true, true
		}
	}
	f := t.changed
	t.mu.Unlock()
	if grew && f != nil {
		f()
	}
}

// addKeys remembers storage keys of marked sites (by site; keys of sites that are not marked
// are left out).
func (t *taintSet) addKeys(bySite map[string][]string) {
	t.mu.Lock()
	grew := false
	for s, ks := range bySite {
		if !t.sites[s] {
			continue
		}
		for _, k := range ks {
			if !validKey(s, k) {
				continue
			}
			if t.keys == nil {
				t.keys = map[string]map[string]bool{}
			}
			if t.keys[s] == nil {
				t.keys[s] = map[string]bool{}
			}
			if !t.keys[s][k] && len(t.keys[s]) < maxKeys {
				t.keys[s][k], grew = true, true
			}
		}
	}
	f := t.changed
	t.mu.Unlock()
	if grew && f != nil {
		f()
	}
}

// maxKeys bounds the storage keys remembered per site.
const maxKeys = 256

// keysOf returns the storage keys remembered for sites.
func (t *taintSet) keysOf(sites []string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, s := range sites {
		for k := range t.keys[s] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// validKey reports whether k is a storage key of a web origin on site: the origin, a slash, and
// what partitions it (nothing for a top-level frame).
func validKey(site, k string) bool {
	if len(k) > 1024 || strings.ContainsAny(k, " \t\r\n\x00") {
		return false
	}
	i := strings.Index(k, "://")
	if i < 0 {
		return false
	}
	j := strings.IndexByte(k[i+3:], '/')
	if j < 0 {
		return false
	}
	o := k[:i+3+j]
	s, ok := siteOf(o)
	return ok && s == site && originOf(o) == o
}

func (t *taintSet) setAll() { t.setAllWhy("") }

// setAllWhy is setAll that records why.
func (t *taintSet) setAllWhy(why string) {
	t.mu.Lock()
	grew := !t.all
	t.all = true
	if why != "" {
		if t.why == nil {
			t.why = map[string]string{}
		}
		t.why["*"] = why
	}
	f := t.changed
	t.mu.Unlock()
	if grew && f != nil {
		f()
	}
}

// hit returns a tainted site among sites ("*" when everything is tainted), or "".
func (t *taintSet) hit(sites map[string]bool) string {
	if h := t.hits(sites); len(h) > 0 {
		return h[0]
	}
	return ""
}

// hits returns the tainted sites among sites, sorted (["*"] when everything is tainted).
func (t *taintSet) hits(sites map[string]bool) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.all {
		return []string{"*"}
	}
	var out []string
	for s := range sites {
		if t.sites[s] {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// remove clears the marks of sites (and their origins). site "*" clears the mark of every site
// as well as the unknown-sites mark.
func (t *taintSet) remove(sites ...string) {
	t.mu.Lock()
	shrank := false
	for _, s := range sites {
		if s == "*" {
			shrank = shrank || t.all || len(t.sites) > 0
			t.all, t.sites, t.origins, t.why = false, map[string]bool{}, map[string]map[string]bool{}, map[string]string{}
			t.keys = nil
			continue
		}
		if t.sites[s] {
			delete(t.sites, s)
			delete(t.origins, s)
			delete(t.keys, s)
			delete(t.why, s)
			shrank = true
		}
	}
	f := t.changed
	t.mu.Unlock()
	if shrank && f != nil {
		f()
	}
}

// list returns the marked sites, sorted, and whether every site is marked.
func (t *taintSet) list() ([]string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.sites))
	for s := range t.sites {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, t.all
}

// cause returns what marked a site last in this session ("" when not known, as for a mark
// loaded from the profile).
func (t *taintSet) cause(site string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.why[site]
}

// originsOf returns the origins remembered for sites.
func (t *taintSet) originsOf(sites []string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, s := range sites {
		for o := range t.origins[s] {
			out = append(out, o)
		}
	}
	sort.Strings(out)
	return out
}

func (t *taintSet) empty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.all && len(t.sites) == 0
}

// linkedSites returns the sites of a tab's frames and of the frames of every tab linked to it
// by an opener. ok is false when any of them could not be read.
func (b *Browser) linkedSites(ctx context.Context, tab string) (map[string]bool, bool) {
	sites, _, ok := b.linkedFrames(ctx, tab)
	return sites, ok
}

// linkedFrames is linkedSites with the web origins of those frames.
func (b *Browser) linkedFrames(ctx context.Context, tab string) (map[string]bool, []string, bool) {
	groups := b.openerGroups()
	g, known := groups[tab]
	if !known {
		return nil, nil, false
	}
	out := map[string]bool{}
	var origins []string
	for t, gt := range groups {
		if gt != g {
			continue
		}
		sites, fo, ok := b.tabFrames(ctx, t)
		if !ok {
			return nil, nil, false
		}
		for s := range sites {
			out[s] = true
		}
		origins = append(origins, fo...)
	}
	return out, origins, true
}

// taintOpen taints every site open in the session. A tab whose frames cannot be read counts
// with its address and its out-of-process frames (cross-site frames run out of process); when
// even that cannot be told, everything is tainted.
func (b *Browser) taintOpen(ctx context.Context, why string) {
	m := pending{why: why}
	b.openMarks(ctx, &m)
	m.apply(&b.rt.taint)
}

// openMarks adds the marks of taintOpen to m, without making them.
func (b *Browser) openMarks(ctx context.Context, m *pending) {
	for _, t := range b.Tabs.List().Tabs {
		sites, ok := b.tabSites(ctx, t.ID)
		if !ok {
			s, sok := frameSite(t.URL, t.URL, true, t.Opener != nil)
			if !sok {
				m.all = true
				return
			}
			sites = map[string]bool{s: true}
			for _, info := range b.inst.Targets.Targets() {
				if info.Type == "iframe" && tabOf(b.inst.Targets, b.Tabs, info, 0) == t.ID {
					fs, fok := frameSite(info.URL, info.URL, false, false)
					if !fok {
						m.all = true
						return
					}
					sites[fs] = true
				}
			}
		}
		m.add(sites, nil)
	}
}

// pending are marks worked out before they are made. Working them out reads the browser (frame
// trees, which a page can hold up); making them only changes memory. armMu is held for the
// making alone, never across a call to the browser, so a page held up at a route cannot hold up
// a secret's last check, and the reverse.
type pending struct {
	why     string
	all     bool // every site
	sites   map[string]bool
	origins []string
}

func (m *pending) add(sites map[string]bool, origins []string) {
	if m.sites == nil {
		m.sites = map[string]bool{}
	}
	for s := range sites {
		m.sites[s] = true
	}
	m.origins = append(m.origins, origins...)
}

func (m *pending) apply(t *taintSet) {
	if len(m.sites) > 0 || len(m.origins) > 0 {
		t.addWhy(m.sites, m.origins, m.why)
	}
	if m.all {
		t.setAllWhy(m.why)
	}
}

// armGeneration returns the count of secrets' last checks so far (see Session.armed). Work
// done without armMu that must not miss such a check reads it before and compares after.
func (rt *Session) armGeneration() uint64 {
	rt.armMu.Lock()
	defer rt.armMu.Unlock()
	return rt.armGen
}

// armRetries bounds how often a guard starts again because a secret's last check fell into it.
const armRetries = 3

// TaintEval records that the agent is about to run script in a tab ("" means the active tab).
// Call it after the evaluate guard passed and before the script runs.
func (b *Browser) TaintEval(ctx context.Context, tab string) {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	b.rt.ranScript.Store(tab, true)
	m := b.evalMarks(ctx, tab)
	b.applyEval(&m)
	b.markKeys(ctx, b.linkedTabs(tab)...)
}

// evalMarks works out the marks of an eval in tab: the sites of its frames and of the tabs
// linked to it, or every open site when those cannot be read.
func (b *Browser) evalMarks(ctx context.Context, tab string) pending {
	m := pending{why: "the agent ran script (eval) in tab " + tab}
	sites, origins, ok := b.linkedFrames(ctx, tab)
	if !ok {
		b.openMarks(ctx, &m)
		return m
	}
	m.add(sites, origins)
	return m
}

// applyEval makes an eval's marks.
func (b *Browser) applyEval(m *pending) {
	// Running script again is the agent's own choice to script the page: the hold on new
	// rewriting routes after a cleaning ends with it (the site is marked again).
	b.rt.routeHold.Store(false)
	m.apply(&b.rt.taint)
}

// linkedTabs returns tab and the tabs linked to it by an opener.
func (b *Browser) linkedTabs(tab string) []string {
	groups := b.openerGroups()
	g, ok := groups[tab]
	if !ok {
		return []string{tab}
	}
	var out []string
	for t, gt := range groups {
		if gt == g {
			out = append(out, t)
		}
	}
	return out
}

// EvalBegin is the evaluate guard and TaintEval together, excluding the last check of the marks
// before a secret's first character (see Session.armed): either the script is refused because the
// tab's page holds the secret, or the secret sees the tab's sites marked. The guard and the marks
// are worked out without armMu; the marks are made under it only if no secret's last check ran
// meanwhile (otherwise it starts again).
func (b *Browser) EvalBegin(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	for range armRetries {
		gen := b.rt.armGeneration()
		if err := b.EvaluateGuard(ctx, tab); err != nil {
			return err
		}
		// From here on what the tab's empty page sends may be the script's (observe.go).
		b.rt.ranScript.Store(tab, true)
		m := b.evalMarks(ctx, tab)
		b.rt.armMu.Lock()
		if b.rt.armGen != gen {
			b.rt.armMu.Unlock()
			continue
		}
		b.applyEval(&m)
		b.rt.armMu.Unlock()
		b.markKeys(ctx, b.linkedTabs(tab)...)
		return nil
	}
	return action.New(vault.CodeEvaluateBlocked,
		"a secret is being typed in this session, so the script was not run",
		"Run it again once the fill or type call has finished.")
}

// TaintEvalRanIn records the document the agent's script actually ran in, by its origin, as the
// page engine read it there (a call may go on into a document that replaced the one the tab
// showed when TaintEval read it). An origin that cannot be told ("" or opaque) marks every site
// open in the session.
func (b *Browser) TaintEvalRanIn(ctx context.Context, tab, origin string) {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	why := "the agent ran script (eval) in tab " + tab
	site, ok := siteOf(origin)
	if o := originOf(origin); !ok || o == "" {
		b.taintOpen(ctx, why)
		return
	}
	b.rt.taint.addWhy(map[string]bool{site: true}, []string{origin}, why)
	b.markKeys(ctx, tab)
}

// beforeChange is the request router's hook for mock and modify rules. While a page of the
// session holds a secret, no rule may change a request of a tab that can reach that page, or
// of that page's site: the request fails instead (when unsure, too). Otherwise the change is
// allowed and taints the request's site and the sites of the tab that made it.
//
// The check and the marks are worked out without armMu (they read frame trees, and the page
// that made the request may be held up until this returns); the marks are made under it only if
// no secret's last check ran meanwhile, otherwise the work starts again.
func (rt *Session) beforeChange(ctx context.Context, c network.Change) bool {
	for range armRetries {
		gen := rt.armGeneration()
		b := rt.current()
		if b == nil {
			return false // between browsers (a restart): nothing can be checked, so nothing changes
		}
		m, keysTab, ok := b.changeMarks(ctx, c)
		if !ok {
			return false
		}
		rt.armMu.Lock()
		if rt.armGen != gen {
			rt.armMu.Unlock()
			continue
		}
		m.apply(&rt.taint)
		rt.armMu.Unlock()
		if keysTab != "" {
			b.markKeys(ctx, keysTab)
		}
		return true
	}
	return false
}

// changeMarks is beforeChange's check and marks, worked out: ok is false when the change is
// refused; keysTab is the tab whose storage keys go with the marks ("" for none).
func (b *Browser) changeMarks(ctx context.Context, c network.Change) (m pending, keysTab string, ok bool) {
	rt := b.rt
	reqSite, reqOK := siteOf(c.URL)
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
	typed := rt.svc.siteRule() && !rt.typed.empty()
	if holders := b.secretHolders(ctx); len(holders) > 0 || !rt.carried.empty() || typed {
		if !known || !reqOK {
			return m, "", false
		}
		r := b.reacher(ctx)
		if b.reachesCarried(ctx, c.Tab) || rt.carried.hit(map[string]bool{reqSite: true}) != "" {
			return m, "", false
		}
		if typed {
			// The site rule (typed.go): content the agent wrote is script on that site.
			if rt.typed.hit(map[string]bool{reqSite: true}) != "" || b.tabCovered(c.Tab) {
				return m, "", false
			}
			linked, ok := b.linkedSites(ctx, c.Tab)
			if !ok || rt.typed.hit(linked) != "" {
				return m, "", false
			}
		}
		for _, h := range holders {
			if r.reaches(c.Tab, h) {
				return m, "", false
			}
			hs, ok := r.sitesOf(h)
			if !ok || hs[reqSite] {
				return m, "", false
			}
		}
	}
	m.why = "a mock or modify route of the agent answered a request"
	if o := originOf(c.URL); o != "" {
		m.why += " to " + o
	}
	if reqOK {
		m.add(map[string]bool{reqSite: true}, []string{originOf(c.URL)})
	} else {
		b.openMarks(ctx, &m) // the request's own site cannot be told
	}
	if !known {
		b.openMarks(ctx, &m)
		return m, "", true
	}
	sites, origins, fok := b.tabFrames(ctx, c.Tab)
	if !fok {
		b.openMarks(ctx, &m)
		return m, "", true
	}
	m.add(sites, origins)
	return m, c.Tab, true
}

// originOf returns the origin (scheme://host[:port]) of a web address, or "".
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + strings.ToLower(u.Host)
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
	sites, err := b.secretSites(ctx, tab, origins)
	if err != nil {
		return err
	}
	return b.rt.secretVerdict(sites)
}

// secretSites returns the sites secretGuard checks: those of origins and of the frames of tab
// and of the tabs linked to it (read from the browser).
func (b *Browser) secretSites(ctx context.Context, tab string, origins []string) (map[string]bool, error) {
	sites := map[string]bool{}
	for _, o := range origins {
		s, ok := siteOf(o)
		if !ok {
			return nil, action.SecretDocumentScripted("")
		}
		sites[s] = true
	}
	linked, ok := b.linkedSites(ctx, tab)
	if !ok {
		return nil, action.SecretDocumentScripted("")
	}
	for s := range linked {
		sites[s] = true
	}
	return sites, nil
}

// secretVerdict is secretGuard's answer for sites, from the marks alone.
func (rt *Session) secretVerdict(sites map[string]bool) error {
	switch hits := rt.taint.hits(sites); {
	case len(hits) == 0:
		return nil
	case hits[0] == "*":
		// Every site is marked (the sites could not be told when it was): the cleaning can clean
		// every site it knows of (scripted.go).
		return &scriptedErr{sites: []string{"*"}, err: action.SecretDocumentScripted("")}
	default:
		return &scriptedErr{sites: hits, err: action.SecretDocumentScripted(strings.Join(hits, ", "))}
	}
}

// scriptedErr is the refusal of a secret on marked sites that are known by name: the sites the
// automatic cleaning may clean.
type scriptedErr struct {
	sites []string
	err   *action.Error
}

func (e *scriptedErr) Error() string { return e.err.Error() }
func (e *scriptedErr) Unwrap() error { return e.err }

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
	unknown := len(origins) == 0
	for _, o := range origins {
		if s, ok := siteOf(o); ok && s != "" {
			sites[s] = true
		} else {
			unknown = true
		}
	}
	// The sites hold the secret for the rest of the session (typed.go); a frame whose site
	// cannot be told makes every site hold it.
	if unknown {
		b.rt.noteTyped(nil)
	} else {
		b.rt.noteTyped(sites)
	}
	// The tab holds it too, wherever it goes from here (cover.go).
	b.coverTabs(map[string]string{tab: "a secret was typed in it"})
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
