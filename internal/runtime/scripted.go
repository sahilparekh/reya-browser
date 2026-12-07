package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Scripted sites: what happens to a secret on a site the agent's code ran on (secrets.scripted_sites).
//
// The marks are the taint set (taint.go). In auto and refuse mode they are kept beside a kept
// profile (scriptedFile, written under the profile's lock that the session holds) and loaded at
// the next session start, since code the agent placed (a service worker, stored script) lives
// in the profile, not in the session. A throwaway profile keeps them in memory. A marks file
// that cannot be read stops the session (fail closed); `reya-browser profile unmark PROFILE '*'`
// replaces it. A write that fails is reported to the agent in a notice (and logged).
//
// auto: a secret asked for on a marked site cleans the site first and answers
// SECRET_SITE_CLEANED, never typing in the same call. Cleaning, in order:
//  1. every mock and modify route of the session is removed (block-only routes stay), and no new
//     one is accepted until the session next types a secret or the agent runs script again;
//  2. every tab with a frame on the site (or whose frames cannot be read) is replaced by a fresh
//     tab, with no opener, which waits on about:blank; the old tab and every popup it opened are
//     closed, so no document, window.name or session storage of theirs is left;
//  3. the site's service workers, cache storage and script-reachable storage are wiped for each
//     of its origins seen in the session (cookies are kept), and under every storage key its
//     frames used while another site framed it: the keys its frames use now, those remembered
//     when it was marked (kept with the marks), and one per origin and top-level site seen in
//     the session; the HTTP cache is cleared;
//  4. the marks are cleared, and then the fresh tabs load the old tabs' addresses: anything that
//     marks the site while they load marks it again, and the cleaning then fails, naming why; so
//     does a fresh page of the site that a service worker answered (none is left to after the
//     wipe, and a site's own worker registers again only once its page has loaded);
//  5. a failed step keeps (or puts back) the marks, and the tabs go back to their addresses.
//
// When every site is marked ("*": the sites could not be told when the agent's code ran), the
// cleaning cleans every site it knows of: those of every open tab and frame and those marked by
// name, with every origin seen for them. Data that the agent's code left for a site that is
// neither open nor marked by name is not wiped then.
//
// Tabs get new labels (the tab layer numbers tabs as they open); the answer lists them.

// Modes of secrets.scripted_sites.
const (
	ScriptedAuto   = "auto"
	ScriptedRefuse = "refuse"
	ScriptedOff    = "off"
)

// scriptedFile holds a kept profile's marks, beside it.
const scriptedFile = "scripted-sites.json"

// wipeTypes are the storage types wiped for a cleaned origin: everything script can read back
// or that runs script, but not cookies.
const wipeTypes = "service_workers,cache_storage,local_storage,indexeddb,file_systems,websql,shared_storage,storage_buckets,interest_groups"

// cleanTimeout bounds a whole cleaning.
const cleanTimeout = 45 * time.Second

func (s *Service) scriptedMode() string {
	switch m := s.cfg.Secrets.ScriptedSites; m {
	case ScriptedRefuse, ScriptedOff:
		return m
	}
	return ScriptedAuto
}

// marksDoc is the stored form of the marks.
type marksDoc struct {
	Version int                  `json:"version"`
	All     bool                 `json:"all,omitempty"`
	Sites   map[string]marksSite `json:"sites"`
}

type marksSite struct {
	Origins []string `json:"origins,omitempty"`
	// Keys are storage keys the site's frames used under other top-level sites (see taintSet).
	Keys []string `json:"keys,omitempty"`
	// Struck marks, in a profile's secret sites, a site where a stored value was found that
	// may not be shown there: tabs showing it answer no calls (strike.go).
	Struck bool `json:"struck,omitempty"`
	// Typed are, in a profile's secret sites, the names of the secrets the service typed on
	// the site. A secret allowed on every site is labelled only on those (strike.go).
	Typed []string `json:"typed,omitempty"`
}

// parseMarks reads a stored marks document. No file (nil) is no marks; anything else that is not
// a marks document of this version (empty, null, other JSON, wrong types, a key that is not a
// site, more storage keys for a site than a session keeps: maxKeys) is an error, never read as
// "nothing marked" and never cut short (a cut list would leave partitions unwiped unseen); the
// session then refuses to start until the operator replaces the file (profile unmark).
func parseMarks(data []byte) (marksDoc, error) { return parseSitesDoc(data, "scripted-sites") }

// parseSitesDoc is parseMarks for a sites file of the profile named what in errors.
func parseSitesDoc(data []byte, what string) (marksDoc, error) {
	if data == nil {
		return marksDoc{Version: 1, Sites: map[string]marksSite{}}, nil
	}
	bad := func(why string) (marksDoc, error) {
		return marksDoc{}, errors.New("the " + what + " file of the profile is not valid: " + why)
	}
	var d marksDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return bad(err.Error())
	}
	if dec.More() {
		return bad("more than one JSON value")
	}
	if d.Version != 1 || d.Sites == nil {
		return bad("not a marks document of version 1")
	}
	for site, e := range d.Sites {
		if n, err := parseSite(site); err != nil || n != site {
			return bad(fmt.Sprintf("%q is not a site", site))
		}
		for _, o := range e.Origins {
			if s, ok := siteOf(o); !ok || s != site || originOf(o) != o {
				return bad(fmt.Sprintf("%q is not an origin of %s", o, site))
			}
		}
		if len(e.Keys) > maxKeys {
			return bad(fmt.Sprintf("%s has %d storage keys, more than the %d a session keeps", site, len(e.Keys), maxKeys))
		}
		for _, k := range e.Keys {
			if !validKey(site, k) {
				return bad(fmt.Sprintf("%q is not a storage key of %s", k, site))
			}
		}
		if len(e.Typed) > maxTypedNames {
			return bad(fmt.Sprintf("%s lists %d secrets, more than the %d a session keeps", site, len(e.Typed), maxTypedNames))
		}
		for _, n := range e.Typed {
			if !vault.ValidName(n) {
				return bad(fmt.Sprintf("%q is not the name of a secret", n))
			}
		}
	}
	return d, nil
}

// maxTypedNames bounds the secrets listed for one site of a profile's secret sites.
const maxTypedNames = 4096

func (d marksDoc) encode() ([]byte, error) {
	d.Version = 1
	return json.MarshalIndent(d, "", "  ")
}

// load replaces the set's marks with a stored document (no change hook).
func (t *taintSet) load(d marksDoc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.all = d.All
	t.sites, t.origins, t.keys = map[string]bool{}, map[string]map[string]bool{}, map[string]map[string]bool{}
	for s, e := range d.Sites {
		if s == "" {
			continue
		}
		t.sites[s] = true
		for _, k := range e.Keys {
			if len(t.keys[s]) >= maxKeys {
				break // parseMarks refuses such a document; this only bounds a document built elsewhere
			}
			if t.keys[s] == nil {
				t.keys[s] = map[string]bool{}
			}
			t.keys[s][k] = true
		}
		for _, o := range e.Origins {
			if t.origins[s] == nil {
				t.origins[s] = map[string]bool{}
			}
			t.origins[s][o] = true
		}
	}
}

// doc returns the set as a stored document.
func (t *taintSet) doc() marksDoc {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := marksDoc{Version: 1, All: t.all, Sites: map[string]marksSite{}}
	for s := range t.sites {
		var os []string
		for o := range t.origins[s] {
			os = append(os, o)
		}
		sort.Strings(os)
		var ks []string
		for k := range t.keys[s] {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		d.Sites[s] = marksSite{Origins: os, Keys: ks}
	}
	return d
}

func (t *taintSet) setChanged(f func()) {
	t.mu.Lock()
	t.changed = f
	t.mu.Unlock()
}

// marks is how a session keeps its marks beside its profile.
type marks struct {
	mu sync.Mutex // serializes writes
	b  *profile.Binding
	// failed is the last write that failed and was not reported yet (see Session.Notices).
	failed string
}

// loadMarks reads a kept profile's marks into the session and keeps them written there from
// now on (auto and refuse mode), and its secret sites (typed.go) in every mode. It returns a function that stops the writing, for when the
// session lets go of the profile.
func (s *Service) loadMarks(rt *Session, b *profile.Binding) (func(), error) {
	stopTyped, err := s.loadTyped(rt, b)
	if err != nil {
		return nil, err
	}
	stop, err := s.loadScripted(rt, b)
	if err != nil {
		stopTyped()
		return nil, err
	}
	return func() { stop(); stopTyped() }, nil
}

// loadScripted is loadMarks for the scripted-site marks alone.
func (s *Service) loadScripted(rt *Session, b *profile.Binding) (func(), error) {
	if b == nil || s.scriptedMode() == ScriptedOff {
		return func() {}, nil
	}
	data, err := b.ReadState(scriptedFile)
	if err != nil {
		return nil, err
	}
	d, err := parseMarks(data)
	if err != nil {
		return nil, action.Wrap(err, session.CodeConfigInvalid, err.Error(),
			"Ask the user to remove the file or clear the profile's marks with `reya-browser profile unmark`.")
	}
	rt.taint.load(d)
	rt.marks.b = b
	rt.taint.setChanged(func() { rt.saveMarks() })
	return func() {
		rt.taint.setChanged(nil)
		rt.marks.mu.Lock()
		rt.marks.b = nil
		rt.marks.mu.Unlock()
	}, nil
}

// saveMarks writes the session's marks beside its profile.
func (rt *Session) saveMarks() {
	rt.marks.mu.Lock()
	defer rt.marks.mu.Unlock()
	b := rt.marks.b
	if b == nil {
		return
	}
	d := rt.taint.doc()
	var err error
	if !d.All && len(d.Sites) == 0 {
		err = b.RemoveState(scriptedFile)
	} else {
		var raw []byte
		if raw, err = d.encode(); err == nil {
			err = b.WriteState(scriptedFile, raw)
		}
	}
	if err != nil {
		rt.svc.log.Warn("could not store the profile's scripted-site marks", "session", rt.id, "err", err)
		rt.marks.failed = err.Error()
	}
}

// marksNotice returns, once, a notice about marks that could not be written beside the profile.
func (rt *Session) marksNotice() *action.Notice {
	rt.marks.mu.Lock()
	defer rt.marks.mu.Unlock()
	if rt.marks.failed == "" {
		return nil
	}
	n := &action.Notice{Type: "scripted.marks_unsaved", Text: rt.svc.Mask(
		"the sites the agent's code ran on could not be written beside the profile (" + rt.marks.failed +
			"); the profile's next session may not know them. Tell the user.")}
	rt.marks.failed = ""
	return n
}

// ScriptedSites returns the sites marked in the session ("*" first when the sites could not be
// told).
func (rt *Session) ScriptedSites() []string {
	sites, all := rt.taint.list()
	if all {
		return append([]string{"*"}, sites...)
	}
	return sites
}

// ---- cleaning ----

// cleanGrace is how long a cleaning goes on after its caller gave up: long enough to reach a
// consistent state (tabs back on their pages, marks kept), short of the whole cleanTimeout.
const cleanGrace = 10 * time.Second

// cleanContext bounds a cleaning: cleanTimeout in all, and cleanGrace once ctx is done.
func cleanContext(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanTimeout)
	stop := context.AfterFunc(ctx, func() {
		t := time.AfterFunc(cleanGrace, cancel)
		context.AfterFunc(cctx, func() { t.Stop() })
	})
	return cctx, func() {
		stop()
		cancel()
	}
}

// cleanResult is what a cleaning changed for the agent: the new label of every reopened tab
// (by old label), and the popups closed.
type cleanResult struct {
	reopened map[string]string
	closed   []string
}

// cleanSites cleans marked sites ("*": every site it knows of) before a secret is typed there
// (see the top of this file).
func (rt *Session) cleanSites(ctx context.Context, b *Browser, sites []string) (res cleanResult, err error) {
	rt.cleanMu.Lock()
	defer rt.cleanMu.Unlock()
	ctx, cancel := cleanContext(ctx)
	defer cancel()
	all := false
	set := map[string]bool{}
	for _, s := range sites {
		if s == "*" {
			all = true
		} else {
			set[s] = true
		}
	}

	// 1. Routes: none of the agent's may rewrite what any page receives from now on.
	rt.routeHold.Store(true)
	for _, ri := range rt.Router.Rules() {
		if ri.Spec.Do == "mock" || ri.Spec.Do == "modify" {
			if err := rt.Router.RemoveRule(ctx, ri.ID); err != nil {
				return res, fmt.Errorf("the agent's route %s could not be removed: %w", ri.ID, err)
			}
		}
	}

	// 2. What to clean: the tabs with a frame on a site (all of them for "*"), the popups they
	// opened, and the origins to wipe.
	list := b.Tabs.List().Tabs
	if len(list) == 0 {
		return res, errors.New("no tab is open to clean through")
	}
	type tabSeen struct {
		sites   map[string]bool
		origins []string
		ok      bool
	}
	seen := map[string]tabSeen{}
	for _, t := range list {
		fs, fo, ok := b.tabFrames(ctx, t.ID)
		seen[t.ID] = tabSeen{fs, fo, ok}
		if all {
			for s := range fs {
				set[s] = true
			}
		}
	}
	if all {
		marked, _ := rt.taint.list()
		for _, s := range marked {
			set[s] = true
		}
	}
	names := make([]string, 0, len(set))
	for s := range set {
		names = append(names, s)
	}
	sort.Strings(names)
	origins := map[string]bool{}
	for _, o := range rt.taint.originsOf(names) {
		origins[o] = true
	}
	for _, s := range names {
		for _, h := range []string{s, "www." + s} {
			origins["https://"+h], origins["http://"+h] = true, true
		}
	}
	var affected []tabs.TabInfo
	isAffected := map[string]bool{}
	for _, t := range list {
		ts := seen[t.ID]
		on := all || !ts.ok
		for s := range ts.sites {
			on = on || set[s]
		}
		for _, o := range ts.origins {
			if s, ok := siteOf(o); ok && set[s] {
				origins[o] = true
			}
		}
		if on {
			affected = append(affected, t)
			isAffected[t.ID] = true
		}
	}
	for _, info := range b.inst.Targets.Targets() {
		if strings.Contains(info.Type, "worker") {
			if o := originOf(info.URL); o != "" {
				if s, ok := siteOf(o); ok && set[s] {
					origins[o] = true
				}
			}
		}
	}
	popups := b.openedBy(list, isAffected)

	// Storage keys: a frame of a site under another top-level site stores under a key partitioned
	// by that site, which wiping the site's origins leaves. The keys its frames use now, those
	// remembered when it was marked, and one for each of its origins under each top-level site
	// seen in the session are wiped too.
	keys := map[string]bool{}
	for _, t := range list {
		for s, ks := range b.tabStorageKeys(ctx, t.ID) {
			if set[s] {
				for _, k := range ks {
					keys[k] = true
				}
			}
		}
	}
	for _, k := range rt.taint.keysOf(names) {
		keys[k] = true
	}
	guessed := map[string]bool{}
	tops := rt.topSites()
	for o := range origins {
		os, _ := siteOf(o)
		for _, top := range tops {
			if ts, _ := siteOf(top); ts != os {
				if k := o + "/^0" + top; !keys[k] {
					guessed[k] = true
				}
			}
		}
	}

	// Replacement tabs, fresh and without an opener, wait on about:blank while the old ones go.
	type repl struct {
		old tabs.TabInfo
		new string
		// from is the count the old tab's document counted from (stale.go). The fresh tab
		// loads the address the old one had, which is as old as that document was: a page
		// from before a value is not made new by being cleaned.
		from uint64
	}
	// again is ctx for loading an old tab's address into its fresh tab.
	again := func(ctx context.Context, r repl) context.Context {
		return epoch.With(ctx, min(r.from, rt.svc.known.From(ctx)))
	}
	var reps []repl
	oldClosed, unmarked := false, false
	defer func() {
		if err == nil {
			return
		}
		// A consistent state after a failure: the marks stand, the tabs show their pages.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), cleanGrace)
		defer rcancel()
		if unmarked {
			rt.remark(sites)
		}
		for _, r := range reps {
			if !oldClosed {
				_ = b.Tabs.CloseTab(rctx, r.new, false)
				continue
			}
			if p, _, perr := b.Page(r.new); perr == nil && reloadable(r.old.URL) {
				_ = p.Navigate(again(rctx, r), page.NavigateOptions{URL: r.old.URL, Common: page.Common{Observe: "none", TimeoutMS: 5000}})
			}
		}
	}()
	active := b.Tabs.ActiveTab()
	for _, t := range affected {
		info, err := b.Tabs.Open(ctx, "about:blank", true)
		if err != nil {
			return res, fmt.Errorf("a fresh tab for %s could not be opened: %w", t.ID, err)
		}
		reps = append(reps, repl{old: t, new: info.ID, from: rt.docFrom(t.ID)})
	}
	oldClosed = true
	for _, id := range popups {
		if err := b.Tabs.CloseTab(ctx, id, false); err != nil {
			if _, gone := b.Tabs.Tab(id); gone != nil {
				continue
			}
			return res, fmt.Errorf("popup %s could not be closed: %w", id, err)
		}
		res.closed = append(res.closed, id)
	}
	res.reopened = map[string]string{}
	for _, r := range reps {
		res.reopened[r.old.ID] = r.new
		if err := b.Tabs.CloseTab(ctx, r.old.ID, false); err != nil {
			if _, gone := b.Tabs.Tab(r.old.ID); gone != nil {
				continue
			}
			return res, fmt.Errorf("tab %s could not be closed: %w", r.old.ID, err)
		}
	}

	// 3. Wipe, through any page session (these calls act on the whole browser profile).
	carrier := ""
	if len(reps) > 0 {
		carrier = reps[0].new
	} else {
		carrier = b.Tabs.ActiveTab()
	}
	tg, err := b.Tabs.Target(carrier)
	if err != nil {
		return res, fmt.Errorf("no tab to clean through: %w", err)
	}
	cs := tg.Session()
	ol := make([]string, 0, len(origins))
	for o := range origins {
		ol = append(ol, o)
	}
	sort.Strings(ol)
	for _, o := range ol {
		if err := cs.Call(ctx, "Storage.clearDataForOrigin", map[string]any{"origin": o, "storageTypes": wipeTypes}, nil); err != nil {
			return res, fmt.Errorf("the stored data of %s could not be wiped: %w", o, err)
		}
	}
	kl := make([]string, 0, len(keys)+len(guessed))
	for k := range keys {
		kl = append(kl, k)
	}
	for k := range guessed {
		kl = append(kl, k)
	}
	sort.Strings(kl)
	for _, k := range kl {
		if err := cs.Call(ctx, "Storage.clearDataForStorageKey", map[string]any{"storageKey": k, "storageTypes": wipeTypes}, nil); err != nil && keys[k] {
			return res, fmt.Errorf("the stored data of %s under another site could not be wiped: %w", strings.SplitN(k, "/^", 2)[0], err)
		}
	}
	if err := cs.Call(ctx, "Network.clearBrowserCache", nil, nil); err != nil {
		return res, fmt.Errorf("the HTTP cache could not be cleared: %w", err)
	}

	// 4. The marks go before the pages load again: whatever marks a site while they load marks it
	// again, and is seen below.
	if all {
		rt.taint.remove("*")
	} else {
		rt.taint.remove(names...)
	}
	unmarked = true
	for _, r := range reps {
		if !reloadable(r.old.URL) {
			continue
		}
		p, _, err := b.Page(r.new)
		if err != nil {
			return res, fmt.Errorf("the fresh tab for %s is gone: %w", r.old.ID, err)
		}
		nr := p.Navigate(again(ctx, r), page.NavigateOptions{URL: r.old.URL, Common: page.Common{Observe: "none", TimeoutMS: 20000}})
		if nr != nil && nr.Error != nil {
			return res, fmt.Errorf("the fresh tab for %s did not load its page (%s)", r.old.ID, nr.Error.Message)
		}
	}
	for _, r := range reps {
		if r.old.ID == active {
			if err := b.Tabs.Switch(ctx, r.new); err != nil {
				return res, fmt.Errorf("the fresh tab for %s could not be made active: %w", r.old.ID, err)
			}
		}
	}
	check := map[string]bool{}
	for _, s := range names {
		check[s] = true
	}
	// After the wipe no service worker of a cleaned site is registered, so none can have answered
	// a fresh page of it: one that did means the wipe missed something.
	for _, r := range reps {
		if s := b.workerServed(ctx, r.new, check, all); s != "" {
			return res, fmt.Errorf("a service worker still answered a page of %s after its data was wiped", s)
		}
	}
	if hits := rt.taint.hits(check); len(hits) > 0 {
		why := rt.taint.cause(hits[0])
		if why == "" {
			why = "the agent's code"
		}
		unmarked = false // marked again: the marks stand as they are
		return res, fmt.Errorf("%s was marked again while its pages loaded: %s", hits[0], why)
	}
	return res, nil
}

// maxTops bounds the top-level sites remembered in a session.
const maxTops = 512

// noteTop remembers the top-level site of a page seen in the session.
func (rt *Session) noteTop(origin string) {
	s, ok := siteOf(origin)
	u, err := url.Parse(origin)
	if !ok || err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return
	}
	rt.topsMu.Lock()
	defer rt.topsMu.Unlock()
	if rt.tops == nil {
		rt.tops = map[string]bool{}
	}
	if len(rt.tops) < maxTops {
		rt.tops[u.Scheme+"://"+s] = true
	}
}

// topSites returns the top-level sites seen in the session.
func (rt *Session) topSites() []string {
	rt.topsMu.Lock()
	defer rt.topsMu.Unlock()
	out := make([]string, 0, len(rt.tops))
	for t := range rt.tops {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// markKeys remembers the storage keys of the frames of tabs for the sites marked among them.
func (b *Browser) markKeys(ctx context.Context, tabs ...string) {
	for _, t := range tabs {
		b.rt.taint.addKeys(b.tabStorageKeys(ctx, t))
	}
}

// jsWorkerServed tells whether a service worker took part in loading the document.
const jsWorkerServed = `function(){var e=performance.getEntriesByType('navigation')[0];return !!(e&&e.workerStart>0)}`

// workerServed returns a site among sites (any web site with all) whose document in a frame of
// tab was loaded through a service worker, or "".
func (b *Browser) workerServed(ctx context.Context, tab string, sites map[string]bool, all bool) string {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	found := ""
	for _, t := range b.frameRoots(tab, tg) {
		var res struct {
			FrameTree frameNode `json:"frameTree"`
		}
		if err := t.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
			continue
		}
		var walk func(n *frameNode, depth int)
		walk = func(n *frameNode, depth int) {
			if n == nil || depth > 64 || found != "" {
				return
			}
			if s, ok := siteOf(n.Frame.SecurityOrigin); ok && webAddress(n.Frame.SecurityOrigin) && (all || sites[s]) {
				var served bool
				if b.inst.Worlds.CallValue(ctx, t.Session(), cdproto.FrameID(n.Frame.ID), jsWorkerServed, nil, &served) == nil && served {
					found = s
					return
				}
			}
			for j := range n.ChildFrames {
				walk(&n.ChildFrames[j], depth+1)
			}
		}
		walk(&res.FrameTree, 0)
	}
	return found
}

// remark puts the marks of sites back after a cleaning that failed once it had cleared them.
func (rt *Session) remark(sites []string) {
	set := map[string]bool{}
	for _, s := range sites {
		if s == "*" {
			rt.taint.setAllWhy("a cleaning that did not finish")
			continue
		}
		set[s] = true
	}
	rt.taint.addWhy(set, nil, "a cleaning that did not finish")
}

// reloadable reports whether a tab's address is loaded again in its fresh tab.
func reloadable(u string) bool {
	return u != "" && u != "about:blank"
}

// openedBy returns the tabs, outside marked, that one of the marked tabs opened (directly or
// through other popups).
func (b *Browser) openedBy(list []tabs.TabInfo, marked map[string]bool) []string {
	parent := map[string]string{}
	for _, t := range list {
		if t.Opener != nil {
			parent[t.ID] = *t.Opener
		} else if info, ok := b.inst.Targets.Get(t.TargetID); ok && info.OpenerID != "" {
			parent[t.ID] = b.Tabs.TabOf(info.OpenerID)
		}
	}
	var out []string
	for _, t := range list {
		if marked[t.ID] {
			continue
		}
		for x, n := parent[t.ID], 0; x != "" && n < len(list); x, n = parent[x], n+1 {
			if marked[x] {
				out = append(out, t.ID)
				break
			}
		}
	}
	return out
}

// RouteCleanGuard refuses a mock or modify route between a cleaning and the next secret typed
// (or the agent's next script): such a route could serve the agent's code into the cleaned
// pages before the secret goes in.
func (rt *Session) RouteCleanGuard() error {
	if !rt.routeHold.Load() {
		return nil
	}
	return action.New(vault.CodeEvaluateBlocked,
		"routes that mock or modify requests are refused until the secret a site was cleaned for has been filled",
		"Fill the secret first; block-only routes are still allowed.")
}

// ---- operator ----

// UnmarkReport is what an operator's unmark did.
type UnmarkReport struct {
	// Cleared are the sites whose marks were cleared; NotMarked those named that had none.
	Cleared, NotMarked []string
	// Left are the sites still marked ("*" first when every site is).
	Left []string
	// Replaced is why the marks file was replaced as a whole (it could not be read), or "".
	Replaced string
}

// UnmarkScriptedSites clears marks of a kept profile that no session holds, for an operator:
// never an agent's tool. It returns the sites still marked. See UnmarkScriptedSitesReport.
func UnmarkScriptedSites(store *profile.Store, profileName string, sites ...string) ([]string, error) {
	r, err := UnmarkScriptedSitesReport(store, profileName, sites...)
	return r.Left, err
}

// UnmarkScriptedSitesReport clears the marks of sites ("*" for all of them) of a kept profile,
// taking the profile's lock for the edit (so it is refused while a session uses the profile). A
// site argument that is not a site is an error and nothing changes. A marks file that cannot be
// read is replaced (no marks) only with "*"; otherwise it is an error.
func UnmarkScriptedSitesReport(store *profile.Store, profileName string, sites ...string) (UnmarkReport, error) {
	return clearSitesFile(store, profileName, scriptedFile, "scripted-sites", sites...)
}

// clearSitesFile clears sites ("*" for all of them) from a sites file of a kept profile (see
// UnmarkScriptedSitesReport); what names the file in errors.
func clearSitesFile(store *profile.Store, profileName, file, what string, sites ...string) (UnmarkReport, error) {
	var r UnmarkReport
	if len(sites) == 0 {
		return r, errors.New("name at least one site, or * for all of them")
	}
	norm := make([]string, len(sites))
	wild := false
	for i, x := range sites {
		n, err := parseSite(x)
		if err != nil {
			return r, err
		}
		norm[i] = n
		wild = wild || n == "*"
	}
	b, err := store.Acquire(profileName, "operator")
	if err != nil {
		return r, err
	}
	defer b.Release()
	data, err := b.ReadState(file)
	if err != nil {
		return r, err
	}
	d, err := parseSitesDoc(data, what)
	if err != nil {
		if !wild {
			return r, fmt.Errorf("%w (name * to replace the file with no marks)", err)
		}
		r.Replaced = err.Error()
		d = marksDoc{Version: 1, Sites: map[string]marksSite{}}
	}
	var t taintSet
	t.load(d)
	before, beforeAll := t.list()
	had := map[string]bool{}
	for _, s := range before {
		had[s] = true
	}
	for _, n := range norm {
		switch {
		case n == "*" && (beforeAll || len(before) > 0):
			r.Cleared = append(r.Cleared, "*")
		case n == "*":
			r.NotMarked = append(r.NotMarked, "*")
		case had[n] && !wild:
			r.Cleared = append(r.Cleared, n)
		case !had[n] && !wild:
			r.NotMarked = append(r.NotMarked, n)
		}
	}
	t.remove(norm...)
	kept := d
	d = t.doc()
	// What the file tells of the sites that stay is kept.
	for s, e := range d.Sites {
		if o, ok := kept.Sites[s]; ok {
			e.Struck, e.Typed = o.Struck, o.Typed
			d.Sites[s] = e
		}
	}
	left, all := t.list()
	if all {
		left = append([]string{"*"}, left...)
	}
	r.Left = left
	if !d.All && len(d.Sites) == 0 {
		return r, b.RemoveState(file)
	}
	raw, err := d.encode()
	if err != nil {
		return r, err
	}
	return r, b.WriteState(file, raw)
}

// CheckSite returns an error when what an operator typed is neither a site (a site, a host or an
// address) nor *.
func CheckSite(x string) error {
	_, err := parseSite(x)
	return err
}

// normalizeSite is parseSite for a value known to be good; a bad one gives "".
func normalizeSite(x string) string {
	s, _ := parseSite(x)
	return s
}

// parseSite turns what an operator typed (a site, a host or an address) into a site, or "*".
// Anything else (empty, spaces, no host) is an error.
func parseSite(x string) (string, error) {
	x = strings.TrimSpace(x)
	if x == "*" {
		return x, nil
	}
	bad := fmt.Errorf("%q is not a site: give a site such as example.com, a host, an address, or * for all", x)
	if x == "" || strings.ContainsAny(x, " \t\r\n") {
		return "", bad
	}
	u := x
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	if originOf(u) == "" {
		return "", bad
	}
	s, ok := siteOf(u)
	if !ok || s == "" {
		return "", bad
	}
	return s, nil
}
