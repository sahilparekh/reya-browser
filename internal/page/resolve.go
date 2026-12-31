package page

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/chromedp/cdproto/accessibility"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

type targetKind int

const (
	kindRef targetKind = iota
	kindCSS
	kindXPath
	kindText
	kindRole
)

// spec is a parsed target: a ref or a selector.
type spec struct {
	raw  string
	kind targetKind
	ref  int
	sel  string
	role string
	name string
	nth  int // -1: not given
}

var roleSelRE = regexp.MustCompile(`^([A-Za-z-]+)\s*(?:\[\s*name\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\]]*))\s*\])?$`)

// parseTarget parses "@e12" / "e12", "css=…", "xpath=…", "text=…",
// "role=button[name="Save"]", a bare XPath (starting with / or (), or a
// bare CSS selector.
func parseTarget(s string, nth int) (spec, error) {
	sp := spec{raw: s, nth: nth}
	t := strings.TrimSpace(s)
	if t == "" {
		return sp, action.InvalidArgs("target", "target", "is empty", "a ref such as @e12 or a selector such as css=#save")
	}
	if ref, ok := snapshot.ParseRef(t); ok {
		sp.kind, sp.ref = kindRef, ref
		return sp, nil
	}
	low := strings.ToLower(t)
	switch {
	case strings.HasPrefix(low, "css="):
		sp.kind, sp.sel = kindCSS, strings.TrimSpace(t[4:])
	case strings.HasPrefix(low, "xpath="):
		sp.kind, sp.sel = kindXPath, strings.TrimSpace(t[6:])
	case strings.HasPrefix(low, "text="):
		sp.kind, sp.name = kindText, strings.Trim(strings.TrimSpace(t[5:]), `"'`)
	case strings.HasPrefix(low, "role="):
		m := roleSelRE.FindStringSubmatch(strings.TrimSpace(t[5:]))
		if m == nil {
			return sp, action.InvalidArgs("target", "target", "is not a role selector", `role=button or role=button[name="Save"]`)
		}
		sp.kind, sp.role = kindRole, strings.ToLower(m[1])
		sp.name = strings.TrimSpace(m[2] + m[3] + m[4])
	case strings.HasPrefix(t, "/") || strings.HasPrefix(t, "("):
		sp.kind, sp.sel = kindXPath, t
	default:
		sp.kind, sp.sel = kindCSS, t
	}
	if (sp.kind == kindCSS || sp.kind == kindXPath) && sp.sel == "" {
		return sp, action.InvalidArgs("target", "target", "has an empty selector", "a selector after the prefix")
	}
	if sp.kind == kindText && sp.name == "" {
		return sp, action.InvalidArgs("target", "target", "has no text", `text=Sign in`)
	}
	return sp, nil
}

// handle is a resolved element.
type handle struct {
	ref     int
	key     snapshot.NodeKey
	sess    *cdp.Session
	role    string
	name    string
	obj     runtime.RemoteObjectID // in our isolated world of the node's frame
	rebound bool
}

func (h *handle) label() string {
	if h.ref > 0 {
		return snapshot.RefLabel(h.ref)
	}
	return ""
}

func (h *handle) desc() string { return action.Describe(h.label(), h.role, h.name) }

// resolve turns a target into a live element handle.
func (p *Page) resolve(ctx context.Context, sp spec) (*handle, error) {
	switch sp.kind {
	case kindRef:
		return p.resolveRef(ctx, sp.ref)
	case kindCSS, kindXPath:
		if err := p.checkQuery(ctx, sp); err != nil {
			return nil, err
		}
		return p.resolveQuery(ctx, sp)
	default:
		return p.resolveAX(ctx, sp)
	}
}

func (p *Page) sessionByID(id string) *cdp.Session {
	s := p.s.Conn().Session(target.SessionID(id))
	if s == nil {
		return nil
	}
	select {
	case <-s.Done():
		return nil
	default:
		return s
	}
}

// frameDoc returns the loader and URL of a frame's current document.
func frameDoc(ctx context.Context, s *cdp.Session, frameID string) (loader, url string, found bool, err error) {
	ft, err := cdproto.Call(ctx, s, page.GetFrameTree, cdproto.Empty{})
	if err != nil {
		return "", "", false, err
	}
	var walk func(t *page.FrameTree) bool
	walk = func(t *page.FrameTree) bool {
		if t == nil || t.Frame == nil {
			return false
		}
		if string(t.Frame.ID) == frameID {
			loader, url, found = string(t.Frame.LoaderID), t.Frame.URL+t.Frame.URLFragment, true
			return true
		}
		for _, c := range t.ChildFrames {
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(ft.FrameTree)
	return loader, url, found, nil
}

func (p *Page) resolveRef(ctx context.Context, ref int) (*handle, error) {
	label := snapshot.RefLabel(ref)
	e, ok := p.reg.Lookup(ref)
	if !ok {
		return nil, action.StaleUnknown(label)
	}
	sess := p.sessionByID(e.SessionID)
	if sess == nil {
		if e.Key.FrameID == string(p.t.ID()) {
			return nil, action.TargetClosed(p.o.Tab)
		}
		// The cross-site frame's session ended: removed or navigated away.
		return nil, action.FrameDetached(label)
	}
	loader, url, found, err := frameDoc(ctx, sess, e.Key.FrameID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, action.FrameDetached(label)
	}
	if loader != e.Key.LoaderID {
		p.reg.Retire(e.Key.Doc(), url)
		if e.NextURL != "" {
			url = e.NextURL
		}
		return nil, action.StaleNavigated(label, url)
	}
	switch e.State {
	case snapshot.Retired:
		p.reg.Revive(e.Key.Doc()) // restored from the back/forward cache
	case snapshot.Expired:
		return nil, action.StaleNavigated(label, e.NextURL)
	}
	h := &handle{ref: ref, key: e.Key, sess: sess, role: e.Role, name: p.Mask(e.Name)}
	if e.State != snapshot.Tombstoned {
		obj, err := p.resolveNode(ctx, sess, e.Key)
		if err == nil {
			h.obj = obj
			return h, nil
		}
		if !errors.Is(err, errNoNode) {
			return nil, err
		}
		p.reg.Tombstone(ref)
	}
	return p.rebind(ctx, e, sess)
}

var errNoNode = errors.New("page: node is gone")

// resolveNode returns a handle to a node in our isolated world of its
// frame, or errNoNode when the node is gone or detached.
func (p *Page) resolveNode(ctx context.Context, sess *cdp.Session, k snapshot.NodeKey) (runtime.RemoteObjectID, error) {
	for attempt := 0; ; attempt++ {
		w, err := p.o.Worlds.Isolated(ctx, sess, cdproto.FrameID(k.FrameID))
		if err != nil {
			return "", err
		}
		res, err := cdproto.Call(ctx, sess, dom.ResolveNode, dom.ResolveNodeParams{
			BackendNodeID: cdproto.BackendNodeID(k.Backend), ExecutionContextID: w.ContextID, ObjectGroup: p.group,
		})
		if err != nil {
			var pe *cdp.ProtocolError
			if errors.As(err, &pe) {
				if strings.Contains(pe.Message, "No node") || strings.Contains(pe.Message, "not found") {
					return "", errNoNode
				}
				if strings.Contains(pe.Message, "context") && attempt == 0 {
					continue // the world went away with a navigation; it is recreated
				}
			}
			return "", err
		}
		if res.Object == nil || res.Object.ObjectID == "" {
			return "", errNoNode
		}
		var connected bool
		if err := p.callOn(ctx, sess, res.Object.ObjectID, jsConnected, nil, &connected); err != nil {
			return "", err
		}
		if !connected {
			return "", errNoNode
		}
		return res.Object.ObjectID, nil
	}
}

// rebind looks for the replacement of a removed node: when the old ref was
// unique in its snapshot and exactly one visible node in the same document
// has the same role, name, scope (nearest named ancestor, landmark or
// dialog) and table column, the ref moves to it (a re-render replaced the node). A control
// whose name reads like an irreversible action is never rebound without a
// scope to match. Otherwise the ref is stale.
func (p *Page) rebind(ctx context.Context, e snapshot.Entry, sess *cdp.Session) (*handle, error) {
	label := snapshot.RefLabel(e.Ref)
	if !e.Unique || e.Name == "" {
		return nil, action.StaleRemoved(label)
	}
	if e.Scope == "" && destructiveName.MatchString(e.Name) {
		return nil, action.StaleRemoved(label)
	}
	t, err := p.capture(ctx)
	if err != nil {
		return nil, err
	}
	var match []*snapshot.Node
	column := snapshot.ColumnFinder()
	t.Walk(func(n *snapshot.Node) {
		if n.Key.FrameID == e.Key.FrameID && n.Key.LoaderID == e.Key.LoaderID && n.Interactive && n.Visible &&
			snapshot.DisplayRole(n) == e.Role && snapshot.CleanName(n.Name) == e.Name && snapshot.ScopeOf(n) == e.Scope &&
			column(n) == e.Column {
			match = append(match, n)
		}
	})
	if len(match) != 1 {
		return nil, action.StaleRemoved(label)
	}
	n := match[0]
	obj, err := p.resolveNode(ctx, sess, n.Key)
	if err != nil {
		return nil, action.StaleRemoved(label)
	}
	if err := p.reg.Rebind(e.Ref, n.Key, n.SessionID); err != nil {
		return nil, err
	}
	return &handle{ref: e.Ref, key: n.Key, sess: sess, role: e.Role, name: p.Mask(e.Name), obj: obj, rebound: true}, nil
}

// destructiveName matches names of controls whose effect cannot be undone.
var destructiveName = regexp.MustCompile(`(?i)\b(delete|remove|erase|destroy|discard|drop|purge|wipe|reset|revoke|cancel|terminate|close account|deactivate|unsubscribe|pay|purchase|buy|order|checkout|confirm|submit|send|transfer|withdraw|publish|deploy|approve|sign)\b`)

// resolveQuery finds an element by CSS (open shadow roots included) or
// XPath in the top-level document.
func (p *Page) resolveQuery(ctx context.Context, sp spec) (*handle, error) {
	kind := "css"
	if sp.kind == kindXPath {
		kind = "xpath"
	}
	var n int
	if err := p.o.Worlds.CallValue(ctx, p.s, "", jsQuery, []any{kind, sp.sel, -1}, &n); err != nil {
		if action.CodeOf(err) == worlds.CodeEvalError {
			return nil, action.InvalidArgs("target", "target", "is not a valid "+kind+" selector: "+action.AsError(err).Message,
				"a CSS selector such as #save or a ref such as @e12")
		}
		return nil, err
	}
	if n == 0 {
		return nil, p.notFound(sp)
	}
	pick := 0
	if sp.nth >= 0 {
		if sp.nth >= n {
			return nil, action.New(action.CodeElementNotFound, fmt.Sprintf("%s matches %d elements; nth %d is out of range", sp.raw, n, sp.nth),
				fmt.Sprintf("Use nth between 0 and %d.", n-1))
		}
		pick = sp.nth
	} else if n > 1 {
		var refs []string
		for i := 0; i < min(n, 5); i++ {
			if h, err := p.queryAt(ctx, kind, sp.sel, i); err == nil {
				refs = append(refs, action.Describe(h.label(), h.role, h.name))
			}
		}
		return nil, action.AmbiguousTarget(sp.raw, n, refs)
	}
	return p.queryAt(ctx, kind, sp.sel, pick)
}

func (p *Page) queryAt(ctx context.Context, kind, sel string, i int) (*handle, error) {
	res, err := p.o.Worlds.Call(ctx, p.s, "", jsQuery, []any{kind, sel, i}, worlds.CallOptions{ObjectGroup: p.group})
	if err != nil {
		return nil, err
	}
	if res == nil || res.ObjectID == "" {
		return nil, errNoNode
	}
	return p.handleForObject(ctx, p.s, "", res.ObjectID)
}

// handleForObject describes an element object of frame (the session's main
// frame when empty) and gives it a ref.
func (p *Page) handleForObject(ctx context.Context, sess *cdp.Session, frame string, obj runtime.RemoteObjectID) (*handle, error) {
	d, err := cdproto.Call(ctx, sess, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: obj})
	if err != nil {
		return nil, err
	}
	if d.Node == nil {
		return nil, errNoNode
	}
	if frame == "" {
		frame = string(sess.TargetID())
	}
	loader, _, _, err := frameDoc(ctx, sess, frame)
	if err != nil {
		return nil, err
	}
	key := snapshot.NodeKey{FrameID: frame, LoaderID: loader, Backend: int64(d.Node.BackendNodeID)}
	role, name := p.axRoleName(ctx, sess, d.Node.BackendNodeID)
	if name != "" && p.UnderSecretRules(ctx) {
		// The browser computes a name from what an element contains and what labels it, the
		// text of fields included. Under the secret rules a field's text is never repeated
		// (fieldlock.go), so a name that repeats one is left out, as a snapshot leaves it out.
		var holds bool
		if err := p.callOn(ctx, sess, obj, jsNameHoldsField, []any{name}, &holds); err != nil || holds {
			name = ""
		}
	}
	name = p.Mask(name) // the name goes into descriptions, which are shortened
	ref := p.reg.AssignKey(key, string(sess.ID()), role, name)
	return &handle{ref: ref, key: key, sess: sess, role: role, name: name, obj: obj}, nil
}

// axRoleName reads a node's role and accessible name.
func (p *Page) axRoleName(ctx context.Context, sess *cdp.Session, backend cdproto.BackendNodeID) (string, string) {
	no := false
	res, err := cdproto.Call(ctx, sess, accessibility.GetPartialAXTree, accessibility.GetPartialAXTreeParams{
		BackendNodeID: backend, FetchRelatives: &no})
	if err != nil {
		return "", ""
	}
	for _, n := range res.Nodes {
		if n.BackendDOMNodeID == backend {
			return axStr(n.Role), snapshot.CleanName(axStr(n.Name))
		}
	}
	return "", ""
}

func axStr(v *accessibility.Value) string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	var s string
	if unmarshal(v.Value, &s) == nil {
		return s
	}
	return strings.Trim(string(v.Value), `"`)
}

// resolveAX finds an element by accessible name (text=) or role (role=) in
// a fresh capture, so closed shadow roots and cross-site frames count too.
func (p *Page) resolveAX(ctx context.Context, sp spec) (*handle, error) {
	t, err := p.capture(ctx)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(snapshot.CleanName(sp.name))
	// Names are compared as the agent is shown them (masked): whether text= or a role's name
	// matches must not tell whether a name holds a secret the snapshot hides.
	equal := func(got, want string) bool { return got == want }
	var exact, partial, structural []*snapshot.Node
	t.Walk(func(n *snapshot.Node) {
		if n.Key.IsZero() || !(n.Visible || n.Role == "file-input") {
			return
		}
		switch sp.kind {
		case kindRole:
			r := strings.ToLower(snapshot.DisplayRole(n))
			if r != sp.role && strings.ToLower(n.Role) != sp.role {
				return
			}
			if want == "" || p.nameMatch(n.Name, want, equal) {
				exact = append(exact, n)
			} else if p.nameMatch(n.Name, want, strings.Contains) {
				partial = append(partial, n)
			}
		case kindText:
			if !n.Interactive && n.Role != "StaticText" && n.Role != "heading" {
				return
			}
			if snapshot.Structural(n) && n.Role != "heading" {
				// A row or table that listens for clicks is meant only when no text in it is.
				if p.nameMatch(n.Name, want, equal) {
					structural = append(structural, n)
				}
				return
			}
			if p.nameMatch(n.Name, want, equal) {
				exact = append(exact, n)
			} else if n.Interactive && p.nameMatch(n.Name, want, strings.Contains) {
				partial = append(partial, n)
			}
		}
	})
	if sp.kind == kindText {
		// Text matches inside an interactive element mean the element.
		exact = liftToInteractive(exact)
		partial = liftToInteractive(partial)
	}
	list := exact
	if len(list) == 0 {
		list = structural
	}
	if len(list) == 0 {
		list = partial
	}
	if len(list) == 0 {
		return nil, p.notFound(sp)
	}
	pick := 0
	if sp.nth >= 0 {
		if sp.nth >= len(list) {
			return nil, action.New(action.CodeElementNotFound, fmt.Sprintf("%s matches %d elements; nth %d is out of range", sp.raw, len(list), sp.nth),
				fmt.Sprintf("Use nth between 0 and %d.", len(list)-1))
		}
		pick = sp.nth
	} else if len(list) > 1 {
		var refs []string
		for _, n := range list[:min(len(list), 5)] {
			ref := p.reg.Assign(n, 0)
			refs = append(refs, action.Describe(snapshot.RefLabel(ref), snapshot.DisplayRole(n), p.seenName(n.Name)))
		}
		return nil, action.AmbiguousTarget(sp.raw, len(list), refs)
	}
	n := list[pick]
	sess := p.sessionByID(n.SessionID)
	if sess == nil {
		return nil, action.FrameDetached(sp.raw)
	}
	obj, err := p.resolveNode(ctx, sess, n.Key)
	if err != nil {
		if errors.Is(err, errNoNode) {
			return nil, p.notFound(sp)
		}
		return nil, err
	}
	ref := p.reg.Assign(n, 0)
	return &handle{ref: ref, key: n.Key, sess: sess, role: snapshot.DisplayRole(n), name: p.seenName(n.Name), obj: obj}, nil
}

// liftToInteractive replaces text and heading matches by their nearest
// interactive ancestor (or keeps them), without duplicates. A row, table or
// other structure that listens for clicks is not one: its middle may be
// another row, and a click on the text reaches its listener.
func liftToInteractive(list []*snapshot.Node) []*snapshot.Node {
	seen := map[*snapshot.Node]bool{}
	var out []*snapshot.Node
	for _, n := range list {
		x := n
		for a := n; a != nil; a = a.Parent {
			if a.Interactive && !snapshot.Structural(a) {
				x = a
				break
			}
		}
		if x.Role == "StaticText" && x.Parent != nil && !x.Parent.Key.IsZero() {
			x = x.Parent
		}
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// notFound builds ELEMENT_NOT_FOUND with the closest names of the last
// snapshot as candidates.
func (p *Page) notFound(sp spec) error {
	p.mu.Lock()
	last := p.last
	p.mu.Unlock()
	needle := sp.name
	if needle == "" {
		needle = sp.sel
	}
	var cands []string
	if last != nil && needle != "" {
		type scored struct {
			s   float64
			txt string
		}
		var all []scored
		for _, ref := range last.Refs {
			n := last.Node(ref)
			if n == nil || n.Name == "" {
				continue
			}
			sc := similarity(strings.ToLower(needle), strings.ToLower(n.Name))
			if sc > 0.2 {
				all = append(all, scored{sc, action.Describe(snapshot.RefLabel(ref), snapshot.DisplayRole(n), snapshot.CleanName(n.Name))})
			}
		}
		sort.SliceStable(all, func(i, j int) bool { return all[i].s > all[j].s })
		for _, c := range all[:min(len(all), 5)] {
			cands = append(cands, c.txt)
		}
	}
	return action.ElementNotFound(sp.raw, cands)
}

// similarity is the trigram overlap of two strings (0..1).
func similarity(a, b string) float64 {
	grams := func(s string) map[string]bool {
		s = "  " + s + " "
		r := []rune(s)
		m := map[string]bool{}
		for i := 0; i+3 <= len(r); i++ {
			m[string(r[i:i+3])] = true
		}
		return m
	}
	ga, gb := grams(a), grams(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	common := 0
	for g := range ga {
		if gb[g] {
			common++
		}
	}
	return float64(common) / float64(max(len(ga), len(gb)))
}

// refLabelOf is a small helper for messages.
func refLabelOf(ref int) string {
	if ref <= 0 {
		return ""
	}
	return "@e" + strconv.Itoa(ref)
}
