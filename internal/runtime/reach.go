package runtime

import (
	"context"
	"net/url"
	"strings"
	"time"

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

// siteOf returns the site of an origin ("https://example.co.uk" for
// "https://login.example.co.uk:8443"), "" for an opaque origin (it reaches nothing), and ok=false
// when the origin cannot be read.
func siteOf(origin string) (site string, ok bool) {
	if origin == "" || origin == "null" || origin == "://" {
		return "", true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" {
		return "", false
	}
	switch u.Scheme {
	case "data", "javascript", "blob", "about":
		return "", true // opaque, or inherited (then the frame tree gives the real origin)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return u.Scheme + "://", true // file: and other host-less schemes share one site
	}
	reg, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		reg = host // an IP address, localhost or a bare public suffix: the host is the site
	}
	return u.Scheme + "://" + reg, true
}

// tabSites returns the sites of every frame of a tab (its own frame tree, plus out-of-process
// frames the target registry knows). ok is false when they cannot be read.
func (b *Browser) tabSites(ctx context.Context, tab string) (map[string]bool, bool) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var res struct {
		FrameTree frameNode `json:"frameTree"`
	}
	if err := tg.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
		return nil, false
	}
	sites := map[string]bool{}
	ok := true
	add := func(origin string) {
		s, known := siteOf(origin)
		if !known {
			ok = false
		}
		if s != "" {
			sites[s] = true
		}
	}
	var walk func(n *frameNode, depth int)
	walk = func(n *frameNode, depth int) {
		if n == nil || depth > 64 {
			ok = false
			return
		}
		origin := n.Frame.SecurityOrigin
		if origin == "" {
			origin = n.Frame.URL
		}
		add(origin)
		for i := range n.ChildFrames {
			walk(&n.ChildFrames[i], depth+1)
		}
	}
	walk(&res.FrameTree, 0)
	for _, info := range b.inst.Targets.Targets() {
		if info.Type == "iframe" && tabOf(b.inst.Targets, b.Tabs, info, 0) == tab {
			add(info.URL)
		}
	}
	return sites, ok
}

// frameNode is one node of Page.getFrameTree's result.
type frameNode struct {
	Frame struct {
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
	groups map[string]string
	sites  map[string]map[string]bool
	known  map[string]bool
}

func (b *Browser) reacher(ctx context.Context) *reacher {
	return &reacher{b: b, ctx: ctx, groups: b.openerGroups(), sites: map[string]map[string]bool{}, known: map[string]bool{}}
}

func (r *reacher) sitesOf(tab string) (map[string]bool, bool) {
	if s, ok := r.sites[tab]; ok {
		return s, r.known[tab]
	}
	s, ok := r.b.tabSites(r.ctx, tab)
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
