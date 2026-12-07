package runtime

import (
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Who can send a tab somewhere.
//
// A value is labelled only in text that comes from the secret's own sites (strike.go). The
// address a text comes from says who serves the document, not who chose what the document was
// asked for: a window that holds a reference to another window can send it to any address,
// and the address, the form it posts and whatever the site repeats of them are then the
// sender's words on the site's page. Two relations give a document that power over another:
//
//   - a document holds the frames inside it, at any depth: those are told with each text as
//     places above its own (abovePlace), by whoever read the text;
//   - a window that opened another, with a reference kept between the two, and the window it
//     opened: either can send the other anywhere. That is kept here, by tab.
//
// For each tab, steerSet keeps the origins that the tabs linked to it by such a reference
// have shown while they were linked, in any of their frames. They only grow: what a window
// was sent to stays where it was sent after the sender has gone. Every text of the tab is
// judged as coming from those places too.
//
// A document that sends its own tab or frame on is told by what it asks for: the address and
// the headers of the request, and its body, are judged as that document's when the request is
// seen (typed.go). One thing is not seen then: a body the browser does not tell whole (a form
// with files, a body too large to tell). The page that answers may repeat it, and nobody read
// it. So steerSet also keeps, by tab and by the site such a form went to, the origins of the
// documents that sent it; the texts of that site's pages in the tab are judged as coming from
// those places too, from then on.
type steerSet struct {
	mu    sync.Mutex
	group map[string]int               // tab -> its group of linked tabs
	tabs  map[int]map[string]bool      // group -> its tabs
	shows map[string]map[string]string // tab -> target -> the origin the target shows now
	steer map[string]map[string]bool   // tab -> origins the tabs linked to it have shown
	lost  map[string]bool              // tabs with a linked window that is not known, or too many origins
	// forms is, by tab and site, the origins that sent the site a form nobody read in the tab
	// ("" among them: a sender that cannot be told).
	forms map[string]map[string]map[string]bool
	next  int
}

// maxSteer bounds the origins kept for one tab. Past it the tab counts as linked to a place
// that is not known.
const maxSteer = 128

func (s *steerSet) initLocked() {
	if s.group == nil {
		s.group = map[string]int{}
		s.tabs = map[int]map[string]bool{}
		s.shows = map[string]map[string]string{}
		s.steer = map[string]map[string]bool{}
		s.lost = map[string]bool{}
		s.forms = map[string]map[string]map[string]bool{}
	}
}

func (s *steerSet) addLocked(tab, origin string) {
	if tab == "" || origin == "" {
		return
	}
	m := s.steer[tab]
	if m == nil {
		m = map[string]bool{}
		s.steer[tab] = m
	}
	if m[origin] {
		return
	}
	if len(m) >= maxSteer {
		s.lost[tab] = true
		return
	}
	m[origin] = true
}

// show records that a target of tab shows a document of origin now ("" for one with no
// address of its own), and counts it for the tabs linked to tab.
func (s *steerSet) show(tab, target, origin string) {
	if tab == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	m := s.shows[tab]
	if m == nil {
		m = map[string]string{}
		s.shows[tab] = m
	}
	m[target] = origin
	if g, ok := s.group[tab]; ok {
		for other := range s.tabs[g] {
			if other != tab {
				s.addLocked(other, origin)
			}
		}
	}
}

// gone forgets a target of tab that went away. What it showed stays counted.
func (s *steerSet) gone(tab, target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.shows[tab]; m != nil {
		delete(m, target)
		if len(m) == 0 {
			delete(s.shows, tab)
		}
	}
}

// link records that a window of tab a and a window of tab b hold a reference to each other
// (one opened the other). Each tab of the two groups now counts what the others show.
func (s *steerSet) link(a, b string) {
	if a == "" || b == "" || a == b {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	ga, oka := s.group[a]
	gb, okb := s.group[b]
	switch {
	case oka && okb && ga == gb:
		return
	case !oka && !okb:
		s.next++
		ga = s.next
		s.tabs[ga] = map[string]bool{a: true, b: true}
		s.group[a], s.group[b] = ga, ga
	case oka && !okb:
		s.tabs[ga][b] = true
		s.group[b] = ga
	case !oka && okb:
		s.tabs[gb][a] = true
		s.group[a] = gb
		ga = gb
	default:
		for t := range s.tabs[gb] {
			s.tabs[ga][t] = true
			s.group[t] = ga
		}
		delete(s.tabs, gb)
	}
	for x := range s.tabs[ga] {
		for y := range s.tabs[ga] {
			if x == y {
				continue
			}
			for _, o := range s.shows[y] {
				s.addLocked(x, o)
			}
		}
	}
}

// unknown records that tab is linked to a window that is not known.
func (s *steerSet) unknown(tab string) {
	if tab == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	s.lost[tab] = true
}

// of returns the origins the tabs linked to tab have shown while linked, in order. known is
// false when one of them cannot be told.
func (s *steerSet) of(tab string) (origins []string, known bool) {
	if tab == "" {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for o := range s.steer[tab] {
		origins = append(origins, o)
	}
	sort.Strings(origins)
	return origins, !s.lost[tab]
}

// linked returns the tabs linked to tab by an opener, tab itself left out, in order.
func (s *steerSet) linked(tab string) []string {
	if tab == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.group[tab]
	if !ok {
		return nil
	}
	var out []string
	for t := range s.tabs[g] {
		if t != tab {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// form records that a document of origin ("" when it cannot be told) sent a page or a frame of
// tab to site with a form nobody read.
func (s *steerSet) form(tab, site, origin string) {
	if tab == "" || site == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	bySite := s.forms[tab]
	if bySite == nil {
		bySite = map[string]map[string]bool{}
		s.forms[tab] = bySite
	}
	m := bySite[site]
	if m == nil {
		if len(bySite) >= maxSteer {
			s.lost[tab] = true
			return
		}
		m = map[string]bool{}
		bySite[site] = m
	}
	if !m[origin] && len(m) >= maxSteer {
		origin = ""
	}
	m[origin] = true
}

// senders returns the origins that sent one of sites a form nobody read in tab, in order.
// known is false when one of them cannot be told.
func (s *steerSet) senders(tab string, sites map[string]bool) (origins []string, known bool) {
	known = true
	if tab == "" || len(sites) == 0 {
		return nil, known
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for site := range sites {
		for o := range s.forms[tab][site] {
			switch {
			case o == "":
				known = false
			case !slices.Contains(origins, o):
				origins = append(origins, o)
			}
		}
	}
	sort.Strings(origins)
	return origins, known
}

// linkedRefusal refuses to type the stored secret name in tab when a window linked to the tab
// by an opener has shown a place that is neither one of the secret's own sites nor one it may
// be typed inside (the origins allowed above its field), or when a document of such a place
// sent the field's site a form nobody read in the tab. That window can send this one
// anywhere, and that form may be what the page shows, so every value found in the tab
// afterwards, the form that submits it included, would be judged as their words: withheld,
// with a strike. Refusing here says so before anything is typed. origins is the field's frame
// chain. A secret allowed on every site is typed where those places are only the field's own
// site and sites it was typed on before.
func (rt *Session) linkedRefusal(name, tab string, origins []string) error {
	linked, known := rt.steer.of(tab)
	sites := map[string]bool{}
	for _, o := range origins {
		if s, ok := siteOf(o); ok && s != "" {
			sites[s] = true
		}
	}
	posted, told := rt.steer.senders(tab, sites)
	if len(linked) == 0 && known && len(posted) == 0 && told {
		return nil
	}
	src := rt.svc.secrets
	if src == nil {
		return nil
	}
	d, embed, ok := src.scope(rt.name, name)
	if !ok {
		return nil
	}
	every := false
	for _, p := range d {
		every = every || p.IsAny()
	}
	field := ""
	if len(origins) > 0 {
		field, _ = siteOf(origins[0])
	}
	allowed := func(o string) bool {
		if every {
			s, ok := siteOf(o)
			return ok && s != "" && (s == field || rt.typedNames.has(name, s))
		}
		po, err := vault.ParseOrigin(o)
		return err == nil && (matchPatterns(d, po) == vault.Matched || matchPatterns(embed, po) == vault.Matched)
	}
	const hint = "Open the page in a tab of its own with tabs(action=new) and type there. The user can allow the other site for this secret as an embedding origin (--embed-origins)."
	bad := ""
	if !known {
		bad = "a site that cannot be told"
	}
	for _, o := range linked {
		if !allowed(o) {
			bad = o
			break
		}
	}
	if bad != "" {
		return action.New(vault.CodeFrameDenied,
			fmt.Sprintf("%s is not typed in this tab: the tab is linked to a window of %s (one opened the other, and can send it anywhere), which is not a site %s is allowed on or inside", name, bad, name), hint)
	}
	if !told {
		bad = "a site that cannot be told"
	}
	for _, o := range posted {
		if !allowed(o) {
			bad = o
			break
		}
	}
	if bad == "" {
		return nil
	}
	return action.New(vault.CodeFrameDenied,
		fmt.Sprintf("%s is not typed in this tab: a page of %s sent this site a form in this tab that could not be read (files, or a large body), and it is not a site %s is allowed on or inside", name, bad, name), hint)
}
