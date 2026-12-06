package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/worlds"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Reach: which tabs of a session can get at another tab's documents. A secret typed into one
// tab can be read by script in any tab that reaches it, and script waiting in one tab can copy
// what is typed into any tab it reaches, so the evaluate guard and the scripted-document rule
// are session-wide by reach, not per tab.
//
// Tab a reaches tab b when they are the same tab, when they are linked by an opener in either
// direction (window.opener and the window window.open returned; followed transitively), or when
// a frame of a and a frame of b are same-site (same scheme and registrable domain: same-site
// documents can share storage and channels, and can become same-origin through document.domain).
// When a tab's frames cannot be read, it is taken to reach everything.

// siteOf returns the site key of an origin or URL for taint and reach: its registrable domain
// ("example.co.uk" for "https://login.example.co.uk:8443"), with scheme and port dropped, since
// http and https pages of one domain share cookies and can frame and navigate each other. An IP
// literal or a single-label host is its own site. Hosts are lower-cased, lose a trailing dot and
// are converted to punycode. Schemes other than http(s) and ws(s) keep their scheme
// ("chrome://newtab"); host-less file: URLs share the site "file://". A blob: URL takes the site
// of the origin inside it.
//
// ok is false when the origin cannot be attributed to a site: "null" and other opaque origins
// (sandboxed frames, data: documents), about: and javascript: URLs, and anything unparsable.
// Callers decide whether a creator frame can stand in for it; otherwise it means unsure.
//
// This key is coarser than the frame-origin check that decides where a secret may be typed,
// which stays exact (scheme, host and port).
func siteOf(origin string) (site string, ok bool) {
	o := strings.TrimSpace(origin)
	if len(o) > 5 && strings.EqualFold(o[:5], "blob:") {
		o = o[5:]
	}
	u, err := url.Parse(o)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "data", "about", "javascript", "blob":
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		if scheme == "file" {
			return "file://", true
		}
		return "", false
	}
	if a, err := idna.Punycode.ToASCII(host); err == nil {
		host = a
	} else {
		return "", false
	}
	reg := host
	if net.ParseIP(host) == nil && strings.Contains(host, ".") {
		if r, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
			reg = r
		}
	}
	switch scheme {
	case "http", "https", "ws", "wss":
		return reg, true
	}
	return scheme + "://" + reg, true
}

// frameSite attributes a frame to a site from its document's real origin. The frame tree's
// own securityOrigin is derived from the frame's address, so it says nothing for an about:srcdoc,
// about:blank, data: or blob: frame and hides that a frame is sandboxed; the document's origin
// (self.origin, read in an isolated world) tells. An opaque origin cannot be attributed (a
// sandboxed frame, a data: document), except for a tab's own empty start page, which holds
// nothing, and a top-level about:blank or data: page with an opener, whose reach is the opener
// link's (see reaches).
func frameSite(docOrigin, frameURL string, top, hasOpener bool) (site string, ok bool) {
	if s, ok := siteOf(docOrigin); ok {
		return s, true
	}
	lu := strings.ToLower(frameURL)
	blank := lu == "" || lu == "about:blank" || strings.HasPrefix(lu, "about:blank#") || strings.HasPrefix(lu, "about:blank?")
	switch {
	case top && blank && !hasOpener:
		return "", true
	case top && hasOpener && (blank || strings.HasPrefix(lu, "data:")):
		return "", true
	}
	return "", false
}

// webAddress reports whether a frame's address names the origin its document has, unless the
// frame is sandboxed: http(s), ws(s) and file addresses.
func webAddress(u string) bool {
	p, err := url.Parse(u)
	if err != nil {
		return false
	}
	switch strings.ToLower(p.Scheme) {
	case "http", "https", "ws", "wss", "file":
		return true
	}
	return false
}

// docOrigin reads the real origin of a frame's document ("null" when opaque).
func (b *Browser) docOrigin(ctx context.Context, s *cdp.Session, frame string) (string, error) {
	if b.inst.Worlds == nil {
		return "", errors.New("no isolated worlds")
	}
	ro, err := b.inst.Worlds.Call(ctx, s, cdproto.FrameID(frame), "function(){return String(self.origin)}", nil,
		worlds.CallOptions{ReturnByValue: true})
	if err != nil || ro == nil {
		return "", errors.Join(err, errors.New("no result"))
	}
	var o string
	if err := json.Unmarshal(ro.Value, &o); err != nil {
		return "", err
	}
	return o, nil
}

// tabSites returns the sites of every frame of a tab (its own frame tree, plus out-of-process
// frames the target registry knows). ok is false when they cannot be read, or a frame cannot be
// attributed to a site. A frame at a web address counts with that address's site even when it
// is sandboxed (that only narrows what it reaches); any other frame counts with its document's
// origin.
func (b *Browser) tabSites(ctx context.Context, tab string) (map[string]bool, bool) {
	return b.tabSitesWithin(ctx, tab, frameReadTimeout)
}

// tabSitesWithin is tabSites with a budget for reading the frames.
func (b *Browser) tabSitesWithin(ctx context.Context, tab string, budget time.Duration) (map[string]bool, bool) {
	sites, _, ok := b.tabFramesWithin(ctx, tab, budget)
	return sites, ok
}

// frameReadTimeout bounds reading a tab's frames. It is short: some callers read them while a
// request of the tab is held (a route deciding on a paused request), and a tab whose document
// request is held cannot answer until it is let go.
const frameReadTimeout = 2 * time.Second

// tabFrames is tabSites with the web origins of the tab's frames too.
func (b *Browser) tabFrames(ctx context.Context, tab string) (map[string]bool, []string, bool) {
	return b.tabFramesWithin(ctx, tab, frameReadTimeout)
}

// tabFramesWithin is tabFrames with a budget for reading the frames. A tab with a JavaScript
// dialog open is not asked: its page answers nothing until the dialog closes.
func (b *Browser) tabFramesWithin(ctx context.Context, tab string, budget time.Duration) (map[string]bool, []string, bool) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, nil, false
	}
	if b.Tabs.Blocked(tab) != nil {
		return nil, nil, false
	}
	hasOpener := b.hasOpener(tab, tg)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	sites := map[string]bool{}
	var origins []string
	ok := true
	for i, t := range b.frameRoots(tab, tg) {
		var res struct {
			FrameTree frameNode `json:"frameTree"`
		}
		if err := t.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
			return nil, nil, false
		}
		var walk func(n *frameNode, depth int)
		walk = func(n *frameNode, depth int) {
			if n == nil || depth > 64 {
				ok = false
				return
			}
			origin := n.Frame.SecurityOrigin
			if !webAddress(n.Frame.URL) {
				if o, err := b.docOrigin(ctx, t.Session(), n.Frame.ID); err == nil {
					origin = o
				} else {
					origin = ""
				}
			}
			if i == 0 && depth == 0 && webAddress(origin) {
				b.rt.noteTop(origin)
			}
			s, known := frameSite(origin, n.Frame.URL, i == 0 && depth == 0, hasOpener)
			if !known {
				ok = false
			}
			if s != "" {
				sites[s] = true
				if webAddress(origin) {
					origins = append(origins, origin)
				}
			}
			for j := range n.ChildFrames {
				walk(&n.ChildFrames[j], depth+1)
			}
		}
		walk(&res.FrameTree, 0)
	}
	return sites, origins, ok
}

// pagePlace returns the place of the page a tab shows now: the origin of its main document
// (for a document with no address of its own, the origin it runs with: an empty page takes
// its opener's). ok is false when it cannot be told. A tab with a JavaScript dialog open is
// not asked (its page answers nothing until the dialog closes): it counts with the address
// its session last told.
func (b *Browser) pagePlace(ctx context.Context, tab string, budget time.Duration) (string, bool) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return "", false
	}
	if b.Tabs.Blocked(tab) != nil {
		if u := b.rt.pageNow(tab); placeOrigin(u) != "" {
			return u, true
		}
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var res struct {
		FrameTree frameNode `json:"frameTree"`
	}
	if err := tg.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
		return "", false
	}
	f := res.FrameTree.Frame
	if webAddress(f.URL) && placeOrigin(f.URL) != "" {
		return f.URL, true
	}
	o, err := b.docOrigin(ctx, tg.Session(), f.ID)
	if err != nil || placeOrigin(o) == "" {
		return "", false
	}
	return o, true
}

// hasOpener reports whether a tab was opened by another page.
func (b *Browser) hasOpener(tab string, tg *targets.Target) bool {
	if info, ok := b.inst.Targets.Get(tg.ID()); ok && info.OpenerID != "" {
		return true
	}
	for _, t := range b.Tabs.List().Tabs {
		if t.ID == tab && t.Opener != nil {
			return true
		}
	}
	return false
}

// frameRoots returns the tab's own target and its out-of-process frames (each with its own
// frame tree).
func (b *Browser) frameRoots(tab string, tg *targets.Target) []*targets.Target {
	roots := []*targets.Target{tg}
	for _, info := range b.inst.Targets.Targets() {
		if info.Type == "iframe" && tabOf(b.inst.Targets, b.Tabs, info, 0) == tab {
			if t := b.inst.Targets.Target(info.TargetID); t != nil {
				roots = append(roots, t)
			}
		}
	}
	return roots
}

// frameNode is one node of Page.getFrameTree's result.
type frameNode struct {
	Frame struct {
		ID             string `json:"id"`
		URL            string `json:"url"`
		SecurityOrigin string `json:"securityOrigin"`
	} `json:"frame"`
	ChildFrames []frameNode `json:"childFrames"`
}

// openerGroups returns, for every tab, the id of its opener group: tabs linked by an opener in
// either direction share one.
func (b *Browser) openerGroups() map[string]string {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		for parent[x] != "" && parent[x] != x {
			x = parent[x]
		}
		return x
	}
	union := func(a, c string) {
		if a == "" || c == "" {
			return
		}
		ra, rc := find(a), find(c)
		if ra != rc {
			parent[ra] = rc
		}
	}
	list := b.Tabs.List().Tabs
	for _, t := range list {
		if parent[t.ID] == "" {
			parent[t.ID] = t.ID
		}
	}
	for _, t := range list {
		if t.Opener != nil {
			union(t.ID, *t.Opener)
		}
		if info, ok := b.inst.Targets.Get(t.TargetID); ok && info.OpenerID != "" {
			// The browser's own record: a window opened with access to its opener.
			if op := b.Tabs.TabOf(info.OpenerID); op != "" && (info.CanAccessOpener || info.OpenerFrameID != "") {
				union(t.ID, op)
			}
		}
	}
	out := make(map[string]string, len(list))
	for _, t := range list {
		out[t.ID] = find(t.ID)
	}
	return out
}

// reacher answers reach questions for one check, reading each tab's frames once.
type reacher struct {
	b      *Browser
	ctx    context.Context
	budget time.Duration // for reading one tab's frames
	groups map[string]string
	sites  map[string]map[string]bool
	known  map[string]bool
}

func (b *Browser) reacher(ctx context.Context) *reacher {
	return b.reacherWithin(ctx, frameReadTimeout)
}

// reacherWithin is reacher with a budget for reading each tab's frames.
func (b *Browser) reacherWithin(ctx context.Context, budget time.Duration) *reacher {
	return &reacher{b: b, ctx: ctx, budget: budget, groups: b.openerGroups(), sites: map[string]map[string]bool{}, known: map[string]bool{}}
}

func (r *reacher) sitesOf(tab string) (map[string]bool, bool) {
	if s, ok := r.sites[tab]; ok {
		return s, r.known[tab]
	}
	s, ok := r.b.tabSitesWithin(r.ctx, tab, r.budget)
	r.sites[tab], r.known[tab] = s, ok
	return s, ok
}

// reaches reports whether tabs a and c can get at each other's documents (see above). Unsure
// means yes.
func (r *reacher) reaches(a, c string) bool {
	if a == c {
		return true
	}
	ga, okA := r.groups[a]
	gc, okC := r.groups[c]
	if !okA || !okC || ga == gc {
		return true
	}
	sa, okA := r.sitesOf(a)
	sc, okC := r.sitesOf(c)
	if !okA || !okC {
		return true
	}
	for s := range sa {
		if sc[s] {
			return true
		}
	}
	return false
}

// urlOrigin is the origin the page engine and the tab layer give a frame from its address:
// scheme and host, lower-cased; "" for an address without a host (about:srcdoc, data:, blob:).
func urlOrigin(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return ""
	}
	return strings.ToLower(p.Scheme) + "://" + strings.ToLower(p.Host)
}

// fieldFramesTraceable reports whether the frame a field is in, and every frame above it, has a
// document origin that can be attributed to a site. The field's frame chain (origins, innermost
// first) is built from frame addresses: a frame without a host (srcdoc, data:, blob:) is folded
// into its parent, and a sandboxed frame shows its address's origin, so the chain alone cannot
// tell an opaque frame. Every frame of the tab whose address-derived origin matches the chain's
// first entry could be the field's frame: all of them, and their ancestors, are checked by their
// documents' real origins. It is false, too, when the frames cannot be read or none matches.
func (b *Browser) fieldFramesTraceable(ctx context.Context, tab string, origins []string) bool {
	if len(origins) == 0 {
		return false
	}
	want := strings.ToLower(origins[0])
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return false
	}
	hasOpener := b.hasOpener(tab, tg)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	type step struct {
		s     *cdp.Session
		frame string
		url   string
		top   bool
	}
	checked := map[string]bool{}
	attributable := func(st step) bool {
		key := string(st.s.ID()) + "/" + st.frame
		if v, ok := checked[key]; ok {
			return v
		}
		o, err := b.docOrigin(ctx, st.s, st.frame)
		_, ok := frameSite(o, st.url, st.top, hasOpener)
		ok = ok && err == nil
		checked[key] = ok
		return ok
	}
	found, bad := false, false
	for i, t := range b.frameRoots(tab, tg) {
		var res struct {
			FrameTree frameNode `json:"frameTree"`
		}
		if err := t.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
			return false
		}
		var walk func(n *frameNode, path []step, parentOrigin string, depth int)
		walk = func(n *frameNode, path []step, parentOrigin string, depth int) {
			if n == nil || depth > 64 || bad {
				bad = true
				return
			}
			path = append(path[:len(path):len(path)], step{t.Session(), n.Frame.ID, n.Frame.URL, i == 0 && depth == 0})
			uo := urlOrigin(n.Frame.URL)
			if uo == "" {
				uo = parentOrigin // folded into the parent; at an out-of-process root, unknown
			}
			if uo == want || uo == "" {
				found = found || uo == want
				for _, st := range path {
					if !attributable(st) {
						bad = true
						return
					}
				}
			}
			for j := range n.ChildFrames {
				walk(&n.ChildFrames[j], path, uo, depth+1)
			}
		}
		walk(&res.FrameTree, nil, "", 0)
		if bad {
			return false
		}
	}
	return found
}

// tabStorageKeys returns the storage keys of a tab's web frames, by the frame's site: the key a
// frame stores under is its origin, partitioned by its top-level site when that is another site.
// Frames whose key cannot be read are left out.
func (b *Browser) tabStorageKeys(ctx context.Context, tab string) map[string][]string {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out := map[string][]string{}
	for _, t := range b.frameRoots(tab, tg) {
		var res struct {
			FrameTree frameNode `json:"frameTree"`
		}
		if err := t.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
			continue
		}
		var walk func(n *frameNode, depth int)
		walk = func(n *frameNode, depth int) {
			if n == nil || depth > 64 {
				return
			}
			if s, ok := siteOf(n.Frame.SecurityOrigin); ok && webAddress(n.Frame.SecurityOrigin) {
				var k struct {
					StorageKey string `json:"storageKey"`
				}
				if err := t.Session().Call(ctx, "Storage.getStorageKeyForFrame", map[string]any{"frameId": n.Frame.ID}, &k); err == nil && k.StorageKey != "" {
					out[s] = append(out[s], k.StorageKey)
				}
			}
			for j := range n.ChildFrames {
				walk(&n.ChildFrames[j], depth+1)
			}
		}
		walk(&res.FrameTree, 0)
	}
	return out
}
