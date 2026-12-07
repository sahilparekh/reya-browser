package events

import (
	"strings"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// Session selectors with special meaning in Filter.Session.
const (
	// DaemonSession selects events that belong to no session (daemon-wide events).
	DaemonSession = ""
	// AllSessions selects events from every session and from the daemon.
	AllSessions = "*"
)

// Filter selects events.
//
// Session picks one session ring: DaemonSession ("") for daemon-wide events, AllSessions ("*") for
// everything, otherwise an exact session id. Tab, when set, must equal the event's tab. Types are
// globs over the dotted type name where '*' matches any run of characters (dots included), so
// "network.*" matches "network.request" and "*" matches everything. An empty Types list matches all types.
type Filter struct {
	Session string
	Tab     string
	Types   []string
	// Exclude are type globs left out even when Types matches them (an empty Types list
	// matches all types but these).
	Exclude []string
	// Private includes the events captured under a private pause (Event.Private), which are
	// left out otherwise: only the operator's readers set it.
	Private bool
	// Stale includes the events captured before the service learned a value it hides
	// (Event.Stamp), which are left out otherwise: only the operator's readers set it, and a
	// reader that sorts events for agents itself.
	Stale bool
}

// Match reports whether e passes the filter. For repeated matching the bus compiles the filter once.
func (f Filter) Match(e Event) bool {
	m := f.compile()
	return m.match(&e)
}

// matcher is a compiled Filter.
type matcher struct {
	session string
	all     bool
	tab     string
	types   []glob
	exclude []glob
	private bool
	// side is set by the bus when the type list names one of its side types.
	side bool
	// stales is Filter.Stale; known is the bus's clock, set by the bus (nil shows everything).
	stales bool
	known  *epoch.Clock
}

// stale reports whether e is kept from this reader because it was captured before the service
// learned a value. Only the stamp is read.
func (m *matcher) stale(e *Event) bool {
	return !m.stales && !m.known.Fresh(e.Stamp)
}

func (f Filter) compile() matcher {
	m := matcher{session: f.Session, all: f.Session == AllSessions, tab: f.Tab, private: f.Private, stales: f.Stale}
	for _, t := range f.Types {
		g := compileGlob(t)
		if g.any {
			// One "*" makes the whole list match everything.
			m.types = nil
			break
		}
		m.types = append(m.types, g)
	}
	for _, t := range f.Exclude {
		m.exclude = append(m.exclude, compileGlob(t))
	}
	return m
}

// match checks every field, including the session.
func (m *matcher) match(e *Event) bool {
	if !m.all && e.Session != m.session {
		return false
	}
	return m.matchInRing(e)
}

// matchInRing checks tab and type only; the caller has already picked the right session ring.
func (m *matcher) matchInRing(e *Event) bool {
	if e.Private && !m.private {
		return false
	}
	if m.tab != "" && e.Tab != m.tab {
		return false
	}
	for i := range m.exclude {
		if m.exclude[i].match(e.Type) {
			return false
		}
	}
	if len(m.types) == 0 {
		return true
	}
	for i := range m.types {
		if m.types[i].match(e.Type) {
			return true
		}
	}
	return false
}

// glob is a pattern where '*' matches any run of characters.
type glob struct {
	any   bool     // pattern is only stars
	parts []string // literal pieces between stars; len 1 means no star
}

func compileGlob(p string) glob {
	if p != "" && strings.Trim(p, "*") == "" {
		return glob{any: true}
	}
	return glob{parts: strings.Split(p, "*")}
}

func (g *glob) match(s string) bool {
	if g.any {
		return true
	}
	if len(g.parts) == 1 {
		return s == g.parts[0]
	}
	first, last := g.parts[0], g.parts[len(g.parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	mid := s[len(first) : len(s)-len(last)]
	for _, p := range g.parts[1 : len(g.parts)-1] {
		i := strings.Index(mid, p)
		if i < 0 {
			return false
		}
		mid = mid[i+len(p):]
	}
	return true
}
