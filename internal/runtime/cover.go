package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Covered tabs: the windows a secret has been in (the site rule, secrets.eval_guard = site).
//
// The site rule (typed.go) follows the sites a typed value reached. A value also lives in the
// window it was typed in: window.name belongs to the window and outlives its documents (the
// browser keeps it when the tab moves to another site), and windows linked by an opener hold
// references to each other that outlive the documents that made them. So the rule follows tabs
// too. A tab is covered
//
//   - from the moment a secret is typed in it (recordHeld);
//   - when it shows a covered site, in its own page or in a frame, at any moment after the site
//     was covered (a tab on the site when it became covered included), or shows a value in its
//     address or title (noteHeldTabs);
//   - when it is linked by an opener, at any time and in either direction, to a covered tab,
//     transitively and through tabs that have closed since (popups a covered tab opens later
//     included), or carries on from one (a prerendered page the browser swapped in);
//   - when where it came from cannot be told (no opener known and not opened by the agent:
//     opened by a person, by a page the session does not follow, or a page the browser swapped
//     in that cannot be traced) and it appeared after a tab of the session was covered: it may
//     be a covered tab under another id.
//
// A covered tab stays covered wherever it navigates, until it closes. Every site a covered tab
// shows, in its page or in a frame, from the moment it is covered, is a covered site from then
// on (typed.go): the window can hand that document what it holds (window.name, postMessage to a
// frame), and the document can keep it in its site's storage. A tab the agent opens with tabs
// new is not covered unless it shows a covered site.
//
// Tab ids are the tab layer's, which never reuses one; a tab's coverage lives as long as its
// browser. When the browser is replaced (a crash and restart), its tabs are gone, the sites stay
// covered, and a tab of the new browser that cannot be traced counts as covered if any tab of
// the session was before it appeared (Session.coveredSince).

type coverState struct {
	mu   sync.Mutex
	tabs map[string]string // covered tab → why
	up   map[string]string // links between tabs, ever: union-find parents
}

func (c *coverState) find(x string) string {
	for i := 0; i < 1<<16; i++ {
		p, ok := c.up[x]
		if !ok || p == x {
			return x
		}
		if gp, ok := c.up[p]; ok {
			c.up[x] = gp // path halving
		}
		x = p
	}
	return x
}

func (c *coverState) union(a, b string) {
	if a == "" || b == "" {
		return
	}
	if c.up == nil {
		c.up = map[string]string{}
	}
	for _, x := range []string{a, b} {
		if _, ok := c.up[x]; !ok {
			c.up[x] = x
		}
	}
	ra, rb := c.find(a), c.find(b)
	if ra != rb {
		c.up[ra] = rb
	}
}

// untraced reports whether where an open tab came from cannot be told: no opener and not the
// agent's own, or an opener guessed from timing. A tab whose origin is not settled yet (the agent
// is opening tabs) is not untraced until it is.
func untraced(l tabs.TabLine) bool {
	if l.Closed || l.Pending {
		// A tab the agent may be opening is decided once its Open returns; links are looked at
		// again at every check.
		return false
	}
	if l.Inferred {
		return true
	}
	return l.Opener == "" && l.Pred == "" && l.Origin != tabs.OriginAgent
}

// coverSync links tabs as the tab layer and the browser report them now (links are never
// undone), spreads coverage over every group that holds a covered tab, covers untraced tabs once
// any tab was covered, and covers the tabs in add (tab → why). It returns the tabs it newly
// covered. It asks the browser nothing.
func (b *Browser) coverSync(add map[string]string) []string {
	lines := b.Tabs.Lineage()
	groups := b.openerGroups()
	c := &b.cover
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tabs == nil {
		c.tabs = map[string]string{}
	}
	for _, l := range lines {
		c.union(l.ID, l.ID)
		c.union(l.ID, l.Opener)
		c.union(l.ID, l.Pred)
	}
	for t, g := range groups {
		c.union(t, g)
	}
	var newly []string
	mark := func(t, why string) {
		if _, ok := c.tabs[t]; !ok && t != "" {
			c.tabs[t] = why
			newly = append(newly, t)
		}
	}
	for t, why := range add {
		mark(t, why)
	}
	if since, ok := b.rt.coveredSince(); ok {
		for _, l := range lines {
			if untraced(l) && !l.Created.Before(since) {
				mark(l.ID, "it appeared after a tab of this session held a secret, and where it came from cannot be told (it was not opened by the agent or by a tab of the session)")
			}
		}
	}
	// Spread over the groups, in a fixed order so the reasons do not depend on map order.
	roots := map[string]string{}
	ids := make([]string, 0, len(c.tabs))
	for t := range c.tabs {
		ids = append(ids, t)
	}
	sort.Strings(ids)
	for _, t := range ids {
		if r := c.find(t); roots[r] == "" {
			roots[r] = t
		}
	}
	for _, l := range lines {
		if from := roots[c.find(l.ID)]; from != "" && from != l.ID {
			mark(l.ID, "it is linked by an opener to tab "+from+", which held a secret")
		}
	}
	if len(newly) > 0 {
		b.rt.noteCovered()
	}
	return newly
}

// noteCovered records that a tab of the session is covered (the first time: when).
func (rt *Session) noteCovered() {
	rt.coverMu.Lock()
	defer rt.coverMu.Unlock()
	if rt.coverAt.IsZero() {
		rt.coverAt = time.Now()
	}
}

// coveredSince returns when a tab of the session was first covered, in any of its browsers.
func (rt *Session) coveredSince() (time.Time, bool) {
	rt.coverMu.Lock()
	defer rt.coverMu.Unlock()
	return rt.coverAt, !rt.coverAt.IsZero()
}

// coverTabs covers tabs (tab → why) and what follows from it: their groups, and the sites they
// show now, which become covered sites.
func (b *Browser) coverTabs(add map[string]string) {
	newly := b.coverSync(add)
	if len(newly) == 0 {
		return
	}
	urls := b.Tabs.FrameURLs()
	sites := map[string]bool{}
	for _, t := range newly {
		for _, u := range urls[t] {
			if s, ok := siteOf(u); ok && s != "" {
				sites[s] = true
			}
		}
	}
	if len(sites) > 0 {
		b.rt.typed.addWhy(sites, nil, "it was shown in a tab that held a secret")
	}
}

// coveredWhy returns why tab is covered ("" when it is not).
func (b *Browser) coveredWhy(tab string) string {
	b.cover.mu.Lock()
	defer b.cover.mu.Unlock()
	return b.cover.tabs[tab]
}

// anyCovered reports whether any tab of the session has been covered.
func (b *Browser) anyCovered() bool {
	_, ok := b.rt.coveredSince()
	return ok
}

// onFrame is the tab layer's hook for a document a frame commits: a covered tab makes the site
// covered; a covered site makes the tab covered. Nothing is followed before the session holds a
// secret.
func (b *Browser) onFrame(tab, u string) {
	rt := b.rt
	if !rt.holdsTyped() && !b.anyCovered() {
		return
	}
	site, ok := siteOf(u)
	if !ok || site == "" {
		return // no site: nothing it shows outlives it
	}
	if tab == "" {
		// A frame whose tab cannot be told: it may be in a covered tab.
		if b.anyCovered() {
			rt.typed.addWhy(map[string]bool{site: true}, nil, "a frame whose tab could not be told showed it while a tab held a secret")
		}
		return
	}
	b.coverTabs(nil) // links seen since the last look
	if b.coveredWhy(tab) != "" {
		rt.typed.addWhy(map[string]bool{site: true}, nil, "it was shown in a tab that held a secret")
		return
	}
	if rt.typed.hit(map[string]bool{site: true}) != "" {
		b.coverTabs(map[string]string{tab: "it showed " + site + ", which held a secret"})
	}
}

// coverSitesGrew covers the tabs that show a covered site now, as far as the tab layer knows
// without asking the browser. It runs whenever the covered sites grow.
func (b *Browser) coverSitesGrew() {
	rt := b.rt
	if rt.typed.empty() {
		return
	}
	add := map[string]string{}
	for tab, us := range b.Tabs.FrameURLs() {
		for _, u := range us {
			s, ok := siteOf(u)
			if !ok || s == "" {
				continue
			}
			if h := rt.typed.hit(map[string]bool{s: true}); h != "" {
				add[tab] = "it showed " + s + ", which held a secret"
				break
			}
		}
	}
	b.coverTabs(add)
}

// typedChanged runs when the session's covered sites change: they are stored beside a kept
// profile, and the tabs on them are covered.
func (rt *Session) typedChanged() {
	rt.saveTyped()
	if b := rt.current(); b != nil {
		b.coverSitesGrew()
	}
}

// coverGroup returns the open tabs linked to tab, ever (tab included).
func (b *Browser) coverGroup(tab string) []string {
	open := map[string]bool{}
	for _, t := range b.Tabs.List().Tabs {
		open[t.ID] = true
	}
	b.cover.mu.Lock()
	defer b.cover.mu.Unlock()
	r := b.cover.find(tab)
	out := []string{tab}
	for t := range b.cover.up {
		if t != tab && open[t] && b.cover.find(t) == r {
			out = append(out, t)
		}
	}
	sort.Strings(out[1:])
	return out
}

// tabBlocked is the refusal of the site rule for a covered tab.
func tabBlocked(why string) error {
	return action.New(vault.CodeEvaluateBlocked,
		"a secret of this session (or of an earlier session of its profile) reached this tab ("+why+"), so scripts are refused on this tab for the rest of the session, wherever it goes: the window keeps what its pages put in it (window.name, references to the windows it opened)",
		"Here, snapshot, read (once no field holds the secret), refs from a snapshot, role= and text= targets, click, fill and wait still work. "+
			"For scripts, open a new tab with tabs(action=new) on a site no secret has reached, or use a new session.")
}

// tabCovered reports whether tab is covered, after taking in what the tab layer knows now.
func (b *Browser) tabCovered(tab string) bool {
	b.coverSitesGrew()
	b.coverTabs(nil)
	return b.coveredWhy(tab) != ""
}

// coverAtGuard brings coverage up to date for a guard on tab, reading the frames of the tabs
// linked to it from the browser. It returns the refusal, or nil.
func (b *Browser) coverAtGuard(ctx context.Context, tab string) error {
	rt := b.rt
	if b.tabCovered(tab) {
		return tabBlocked(b.coveredWhy(tab))
	}
	if rt.typed.empty() {
		return nil
	}
	sites := map[string]bool{}
	hitTabs := map[string]string{}
	for _, t := range b.coverGroup(tab) {
		s, ok := b.tabSitesWithin(ctx, t, guardReadTimeout)
		if !ok {
			return siteBlocked("")
		}
		for x := range s {
			sites[x] = true
			if h := rt.typed.hit(map[string]bool{x: true}); h != "" && hitTabs[t] == "" {
				hitTabs[t] = "it showed " + x + ", which held a secret"
			}
		}
	}
	if h := rt.typed.hit(sites); h != "" {
		b.coverTabs(hitTabs)
		return siteBlocked(h)
	}
	return nil
}

// Files. A file the session downloaded is a way out for a value, as the clipboard is: a page's
// own script can write what a form holds into a download, and a file given to a page on another
// site is readable by script there. So once the session holds a secret (it typed one, or its
// kept profile carries covered sites), no file of its download folder is given to any page.
// Files the application writes itself (recordings, exports, screenshots, profiles, logs) never
// are: the data folder and the application's other folders are refused, whatever they are
// configured to be (tabs.UploadPolicy).

// uploadGuard is the upload policy's guard: it refuses a file of the session's download folder
// once the session holds a secret. With secrets.eval_guard = document it allows them, as that
// mode allows script on the sites.
func (rt *Session) uploadGuard(real string) error {
	if !rt.svc.siteRule() || !rt.holdsTyped() || rt.downloadDir == "" || !tabs.Within(real, rt.downloadDir) {
		return nil
	}
	return action.New(tabs.CodeUploadPathNotAllowed,
		"files this session downloaded cannot be uploaded once a secret was typed in the session (or its profile carries sites a secret reached): a page may have written the secret into one, and script on the receiving site could read it",
		"Upload files from the session's upload folder or the configured upload folders instead, or give the content inline with files.")
}

// ownFolders are the application's folders outside its data folder, and its token and key
// files, whose files are never uploaded.
func (s *Service) ownFolders() []string {
	d := s.o.Dirs
	out := []string{d.Config, d.Cache, d.Run, d.Logs, s.cfg.Server.APITokenFile, s.cfg.Server.OperatorTokenFile}
	if f := os.Getenv("REYA_BROWSER_VAULT_KEY_FILE"); f != "" {
		out = append(out, f)
	}
	return slices.DeleteFunc(out, func(p string) bool { return p == "" || !filepath.IsAbs(p) })
}
