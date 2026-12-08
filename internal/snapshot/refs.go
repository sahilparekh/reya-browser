package snapshot

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// State is the lifecycle state of a ref.
type State uint8

// Ref states.
const (
	// Live: the node was in the latest capture of its document.
	Live State = iota
	// Tombstoned: the document is the same but the node is gone (removed or
	// replaced by a re-render).
	Tombstoned
	// Retired: the frame now shows another document. A back/forward
	// navigation that restores the old document from the cache revives it.
	Retired
	// Expired: the document is too old to come back.
	Expired
)

// String returns the state's name.
func (s State) String() string {
	switch s {
	case Tombstoned:
		return "tombstoned"
	case Retired:
		return "retired"
	case Expired:
		return "expired"
	default:
		return "live"
	}
}

// Entry is what the registry knows about one ref.
type Entry struct {
	Ref       int
	Key       NodeKey
	SessionID string
	Role      string
	Name      string
	Hint      string
	// Unique is true when no other ref in the snapshot that last printed
	// this one had the same role, name and hint, which is what makes a
	// rebind after a re-render safe.
	Unique bool
	// Scope is the node's nearest named ancestor, landmark or dialog
	// ("dialog \"Delete file\""), recorded when the ref was printed. A
	// rebind must find the replacement in the same scope.
	Scope string
	// Column is the header of the table column the node sat in when the
	// ref was last printed, "" outside a table. Alike controls in a row
	// ("PDF" under "Insured Copy" and under "Agent Copy") are told apart by
	// it alone, so a rebind must find the replacement in the same column.
	Column   string
	LastSnap int
	State    State
	// NextURL is the URL of the document that replaced this ref's
	// document (for Retired and Expired refs).
	NextURL string
}

// Label returns "@eN".
func (e Entry) Label() string { return RefLabel(e.Ref) }

// RefLabel formats a ref number as "@eN".
func RefLabel(ref int) string { return "@e" + strconv.Itoa(ref) }

// ParseRef parses "@e12", "e12" or "@E12" into 12. ok is false for anything
// that is not a ref.
func ParseRef(s string) (int, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "@")
	if len(s) < 2 || (s[0] != 'e' && s[0] != 'E') {
		return 0, false
	}
	n, err := strconv.Atoi(s[1:])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// maxRetired is how many replaced documents per frame keep their refs for a
// back/forward restore.
const maxRetired = 4

// maxEntries bounds the registry; the oldest expired entries are dropped
// first.
const maxEntries = 100000

type frameHistory struct {
	current string
	url     string
	retired []string // older loaders, most recent last
}

// Registry maps DOM nodes to refs for one tab. Ref numbers only grow and are
// never reused in the tab's lifetime. It is safe for concurrent use.
type Registry struct {
	mu     sync.Mutex
	next   int
	byKey  map[NodeKey]int
	byRef  map[int]*Entry
	frames map[string]*frameHistory
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byKey: map[NodeKey]int{}, byRef: map[int]*Entry{}, frames: map[string]*frameHistory{}}
}

// Observe records the documents of a capture: refs of replaced documents
// retire, refs of a document restored from the back/forward cache revive,
// and refs whose node is missing from its (still current) document are
// tombstoned.
func (r *Registry) Observe(docs []Doc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range docs {
		if d.FrameID == "" || d.LoaderID == "" {
			continue
		}
		h := r.frames[d.FrameID]
		if h == nil {
			h = &frameHistory{}
			r.frames[d.FrameID] = h
		}
		if h.current != d.LoaderID {
			if h.current != "" {
				r.setDocStateLocked(d.FrameID, h.current, Retired, d.URL)
				h.retired = append(h.retired, h.current)
			}
			// A restored document comes back to life.
			for i, l := range h.retired {
				if l == d.LoaderID {
					h.retired = append(h.retired[:i], h.retired[i+1:]...)
					r.setDocStateLocked(d.FrameID, l, Live, "")
					break
				}
			}
			for len(h.retired) > maxRetired {
				r.setDocStateLocked(d.FrameID, h.retired[0], Expired, "")
				h.retired = h.retired[1:]
			}
			h.current = d.LoaderID
		}
		h.url = d.URL
		if d.Backends != nil {
			for _, e := range r.byRef {
				if e.Key.FrameID == d.FrameID && e.Key.LoaderID == d.LoaderID {
					if d.Backends[e.Key.Backend] {
						if e.State == Tombstoned {
							e.State = Live
						}
					} else if e.State == Live {
						e.State = Tombstoned
					}
				}
			}
		}
	}
	r.pruneLocked()
}

func (r *Registry) setDocStateLocked(frame, loader string, st State, next string) {
	for _, e := range r.byRef {
		if e.Key.FrameID != frame || e.Key.LoaderID != loader {
			continue
		}
		if st == Live {
			if e.State == Retired {
				e.State = Live
				e.NextURL = ""
			}
			continue
		}
		e.State = st
		if next != "" {
			e.NextURL = next
		}
		if st == Expired {
			delete(r.byKey, e.Key)
		}
	}
}

func (r *Registry) pruneLocked() {
	if len(r.byRef) <= maxEntries {
		return
	}
	for ref := 1; ref < r.next && len(r.byRef) > maxEntries; ref++ {
		if e := r.byRef[ref]; e != nil && e.State == Expired {
			delete(r.byRef, ref)
		}
	}
}

// Assign returns the ref of a node, minting a new one the first time the
// node is seen. snap is the number of the snapshot printing it.
func (r *Registry) Assign(n *Node, snap int) int {
	if n == nil || n.Key.IsZero() {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref, ok := r.byKey[n.Key]; ok {
		if e := r.byRef[ref]; e != nil {
			e.Role, e.Name, e.SessionID, e.LastSnap, e.State = displayRole(n), nameText(n.Name, 80), n.SessionID, snap, Live
			e.Scope = ScopeOf(n)
			return ref
		}
	}
	r.next++
	ref := r.next
	r.byKey[n.Key] = ref
	r.byRef[ref] = &Entry{Ref: ref, Key: n.Key, SessionID: n.SessionID, Role: displayRole(n),
		Name: nameText(n.Name, 80), Scope: ScopeOf(n), LastSnap: snap}
	return ref
}

// ScopeOf describes a node's nearest enclosing named element, landmark or
// dialog, as role plus name; "" when there is none below the document.
func ScopeOf(n *Node) string {
	for a := n.Parent; a != nil; a = a.Parent {
		switch a.Role {
		case "RootWebArea", "WebArea":
			return ""
		case "generic", "StaticText", "none", "presentation", "LabelText", "paragraph", "listitem", "cell", "gridcell", "row":
			if a.Name == "" || a.Role != "row" {
				continue
			}
		}
		name := nameText(a.Name, 80)
		if name != "" || landmarkRoles[a.Role] || liveRoles[a.Role] || a.Role == "dialog" || a.Role == "alertdialog" || a.Role == "Iframe" {
			return a.Role + " " + `"` + name + `"`
		}
	}
	return ""
}

// AssignKey is Assign for a node known only by key (for example the element
// covering a click target), with the role and name to report.
func (r *Registry) AssignKey(k NodeKey, sessionID, role, name string) int {
	if k.IsZero() {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref, ok := r.byKey[k]; ok {
		if e := r.byRef[ref]; e != nil {
			e.State = Live
			if role != "" {
				e.Role = role
			}
			if name != "" {
				e.Name = name
			}
			return ref
		}
	}
	r.next++
	ref := r.next
	r.byKey[k] = ref
	r.byRef[ref] = &Entry{Ref: ref, Key: k, SessionID: sessionID, Role: role, Name: name}
	return ref
}

// SetHint records a ref's disambiguation hint and whether it was unique in
// its snapshot.
// SetHint records the hint a ref was printed with, the table column it sat
// in, and whether that made it unique.
func (r *Registry) SetHint(ref int, hint, column string, unique bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.byRef[ref]; e != nil {
		e.Hint, e.Column, e.Unique = hint, column, unique
	}
}

// Lookup returns the entry of ref.
func (r *Registry) Lookup(ref int) (Entry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byRef[ref]
	if e == nil {
		return Entry{}, false
	}
	return *e, true
}

// RefOf returns the ref of a node key, if it has one.
func (r *Registry) RefOf(k NodeKey) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref, ok := r.byKey[k]
	return ref, ok
}

// Tombstone marks a ref's node as gone.
func (r *Registry) Tombstone(ref int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.byRef[ref]; e != nil && e.State == Live {
		e.State = Tombstoned
	}
}

// Retire marks every ref of a document as replaced by a document at next.
func (r *Registry) Retire(k DocKey, next string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.frames[k.FrameID]
	if h != nil && h.current == k.LoaderID {
		h.retired = append(h.retired, h.current)
		h.current = ""
	}
	r.setDocStateLocked(k.FrameID, k.LoaderID, Retired, next)
}

// Revive marks every ref of a document live again (a back/forward restore).
func (r *Registry) Revive(k DocKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setDocStateLocked(k.FrameID, k.LoaderID, Live, "")
}

// Rebind points ref at another node (the same control after a re-render).
// The new node's own ref, if it has one, is kept; ref becomes an alias.
func (r *Registry) Rebind(ref int, k NodeKey, sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byRef[ref]
	if e == nil {
		return fmt.Errorf("snapshot: unknown ref %d", ref)
	}
	if r.byKey[e.Key] == ref {
		delete(r.byKey, e.Key)
	}
	e.Key, e.SessionID, e.State = k, sessionID, Live
	if _, taken := r.byKey[k]; !taken {
		r.byKey[k] = ref
	}
	return nil
}

// Len returns the number of refs handed out.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next
}
