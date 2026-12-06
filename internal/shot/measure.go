package shot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/domsnapshot"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Field is one element (or text node) whose pixels must never leave this
// package: a field that received secret characters, or any node the
// caller wants hidden.
type Field struct {
	// Session is the CDP session that owns the node: the tab's page
	// session, or the session of the cross-site frame the node lives in.
	// Nodes of same-site frames belong to the page session.
	Session *cdp.Session
	// Node is the node's backend node id in that session.
	Node cdproto.BackendNodeID
}

// Sensitive says what to paint over in a capture.
type Sensitive struct {
	// Fields are elements flagged by the caller, typically every field
	// that received secret characters.
	Fields []Field
	// Rects are extra areas in page coordinates (CSS pixels of the
	// top-level document, see the package documentation).
	Rects []Rect
	// NoDetect turns off automatic detection. By default every password
	// input, one-time-code input (including one-character code boxes) and
	// element drawn with masked characters (-webkit-text-security) in the
	// page and in all of its frames is masked as well.
	NoDetect bool
	// Children returns the attached cross-site frame sessions whose
	// parent is s. Nil means every attached "iframe" session of the
	// connection whose parent is s.
	Children func(s *cdp.Session) []*cdp.Session
	// Worlds, when set, is used to read cross-site frame viewport sizes
	// (innerWidth/innerHeight, which include scrollbars). Without it the
	// layout viewport size is used.
	Worlds *worlds.Registry
	// FrameTimeout bounds the work in each cross-site frame. A frame that
	// does not answer in time is masked whole. Zero means
	// DefaultFrameTimeout.
	FrameTimeout time.Duration
	// Match, when set, is asked at every measurement (so before and after
	// each capture) which rendered nodes of a session show something that
	// must not leave: it gets one document of the session's layout
	// snapshot (nodes with their attributes and field values, layout boxes
	// and the rendered text, generated content included) and returns the
	// indexes of d's nodes to paint over. Each is painted over by its own
	// layout boxes, or those of its descendants when it has none; an option
	// of a closed list by the list. The boxes come from the same snapshot
	// as the text, so a node the page replaces meanwhile is still covered
	// where it was drawn, and one that moves or disappears between the
	// measurements before and after the capture makes them differ, which
	// fails closed like a moving field. root says d is the session's own
	// document, not that of a frame inside it.
	Match func(s *cdp.Session, d *domsnapshot.DocumentSnapshot, strs []string, root bool) []int
	// Styles names computed style properties the snapshot given to Match
	// carries for every layout box (d.Layout.Styles, in this order). Empty
	// means none.
	Styles []string
}

// DefaultFrameTimeout bounds the measurement of one cross-site frame.
const DefaultFrameTimeout = 3 * time.Second

// Region kinds.
const (
	KindPassword   = "password"      // input type=password, or autocomplete=current-/new-password
	KindOTP        = "one-time-code" // one-time-code inputs and one-character code boxes
	KindMaskedText = "masked-text"   // drawn with -webkit-text-security
	KindFlagged    = "flagged"       // a caller Field
	KindRect       = "rect"          // a caller Rect
	KindFrame      = "frame"         // a whole cross-site frame that could not be measured
	KindMatched    = "matched"       // a rendered node Sensitive.Match picked
)

// Region is one area to paint over, in page coordinates.
type Region struct {
	Kind string
	Poly Polygon
}

// Measurement is where the sensitive areas of a page are at one moment.
type Measurement struct {
	Regions []Region
	// Viewport is the visible area in page coordinates: its origin is
	// the scroll offset.
	Viewport Rect
	// Content is the whole document, in page coordinates.
	Content Rect

	// scopes are the sessions whose content can move a region, by id.
	scopes scopes
}

// Polys returns the outlines of all regions.
func (m *Measurement) Polys() []Polygon {
	out := make([]Polygon, len(m.Regions))
	for i, r := range m.Regions {
		out[i] = r.Poly
	}
	return out
}

// same reports whether m and o put the same areas at the same places
// (within tol CSS pixels) for the same scroll offset.
func (m *Measurement) same(o *Measurement, tol float64) bool {
	if m.Viewport != o.Viewport {
		return false
	}
	if len(m.Regions) != len(o.Regions) {
		return false
	}
	for i := range m.Regions {
		if m.Regions[i].Kind != o.Regions[i].Kind {
			return false
		}
	}
	return samePolys(m.Polys(), o.Polys(), tol)
}

// level is one session of the tab with the maps from its viewport out to
// the top-level viewport (innermost first).
type level struct {
	s     *cdp.Session
	chain []frameMap
	top   bool
	// up[i] is the session that chain[i] maps into, and owners[i] the
	// nodes of up[i] that hold the frame chain[i] maps (its owner element
	// and that element's ancestors).
	up     []*cdp.Session
	owners []map[cdproto.BackendNodeID]bool
	turned []bool // owners[i] is drawn with a transform
}

// Measure finds the sensitive areas of the page behind s (a page
// target's session) and of all its frames, and returns them in page
// coordinates. It runs no script in the page (cross-site frame sizes come
// from our isolated world when Worlds is set) and changes nothing the page
// can observe.
//
// It fails closed: an error means the areas are unknown, never that there
// are none. A cross-site frame that cannot be measured is returned as one
// region covering the whole frame.
func Measure(ctx context.Context, s *cdp.Session, sens Sensitive) (*Measurement, error) {
	lm, err := cdproto.Call(ctx, s, page.GetLayoutMetrics, cdproto.Empty{})
	if err != nil {
		return nil, err
	}
	m := &Measurement{scopes: scopes{}}
	if vv := lm.CSSVisualViewport; vv != nil {
		m.Viewport = Rect{vv.PageX, vv.PageY, vv.ClientWidth, vv.ClientHeight}
	} else if lv := lm.CSSLayoutViewport; lv != nil {
		m.Viewport = Rect{float64(lv.PageX), float64(lv.PageY), float64(lv.ClientWidth), float64(lv.ClientHeight)}
	}
	if cs := lm.CSSContentSize; cs != nil {
		m.Content = Rect{0, 0, cs.Width, cs.Height}
	}
	if sens.FrameTimeout <= 0 {
		sens.FrameTimeout = DefaultFrameTimeout
	}
	kids := sens.Children
	if kids == nil {
		kids = children
	}
	fields := map[target.SessionID][]cdproto.BackendNodeID{}
	for _, f := range sens.Fields {
		if f.Session == nil {
			return nil, errors.New("shot: a sensitive field has no session")
		}
		k := f.Session.ID()
		fields[k] = append(fields[k], f.Node)
	}
	for _, r := range sens.Rects {
		m.Regions = append(m.Regions, Region{Kind: KindRect, Poly: r.Polygon()})
	}

	// Breadth first; the frames of one depth are measured in parallel, and
	// their results are joined in a fixed order (frames sorted by target
	// id), so two measurements of an unchanged page compare equal.
	batch := []level{{s: s, top: true}}
	for len(batch) > 0 {
		results := make([]levelResult, len(batch))
		sem := make(chan struct{}, maxParallelFrames)
		var wg sync.WaitGroup
		for i, l := range batch {
			flagged := fields[l.s.ID()]
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				results[i] = runLevel(ctx, l, sens, flagged, kids)
			}()
		}
		wg.Wait()
		var next []level
		for i, l := range batch {
			r := results[i]
			delete(fields, l.s.ID())
			if r.err != nil {
				if l.top {
					return nil, r.err
				}
				// The frame's content is unknown: cover the whole frame,
				// which also covers every frame inside it.
				r.regions, r.scopes = nil, scopes{}
				if p := mapChain(l.chain[0].box().Polygon(), l.chain); len(p) > 0 {
					r.regions = []Region{{Kind: KindFrame, Poly: p}}
					r.scopes.noteChain(l, l.chain[0].box().Polygon(), false)
				}
				for _, c := range kids(l.s) {
					dropSubtree(c, kids, fields)
				}
				r.children = nil
			}
			for _, reg := range r.regions {
				reg.Poly = reg.Poly.Translate(m.Viewport.X, m.Viewport.Y)
				m.Regions = append(m.Regions, reg)
			}
			m.scopes.merge(r.scopes)
			for _, c := range r.children {
				if !c.rendered {
					// A frame without a box shows nothing; its flagged
					// fields have nothing to cover either.
					dropSubtree(c.s, kids, fields)
					continue
				}
				next = append(next, level{
					s:      c.s,
					chain:  append([]frameMap{c.m}, l.chain...),
					up:     append([]*cdp.Session{l.s}, l.up...),
					owners: append([]map[cdproto.BackendNodeID]bool{c.owner}, l.owners...),
					turned: append([]bool{c.turned}, l.turned...),
				})
			}
		}
		batch = next
	}
	if len(fields) > 0 {
		return nil, errors.New("shot: a sensitive field is in a frame that is not part of this tab")
	}
	return m, nil
}

// frameBudget bounds the work in one cross-site frame. Tests replace it to
// make a frame's budget run out before the frame is asked anything: a tiny
// FrameTimeout does not, as Go's monotonic clock on Windows advances only at
// timer interrupts, so a 1ns deadline can still be ahead while a frame
// answers a few calls.
var frameBudget = context.WithTimeout

// maxParallelFrames bounds the cross-site frames measured at once.
const maxParallelFrames = 8

type childFrame struct {
	s        *cdp.Session
	m        frameMap
	owner    map[cdproto.BackendNodeID]bool // the frame's owner element and its ancestors, in the parent
	turned   bool                           // the owner element or an ancestor has a transform
	rendered bool
}

type levelResult struct {
	regions  []Region
	scopes   scopes
	children []childFrame
	err      error
}

// runLevel measures one session and locates its cross-site frames. Work in
// a cross-site frame is bounded by FrameTimeout.
func runLevel(ctx context.Context, l level, sens Sensitive, flagged []cdproto.BackendNodeID, kids func(*cdp.Session) []*cdp.Session) levelResult {
	if !l.top {
		var cancel context.CancelFunc
		ctx, cancel = frameBudget(ctx, sens.FrameTimeout)
		defer cancel()
	}
	var r levelResult
	var t *tree
	if r.regions, r.scopes, t, r.err = measureLevel(ctx, l, sens, flagged); r.err != nil {
		return r
	}
	cs := kids(l.s)
	sort.Slice(cs, func(i, j int) bool { return cs[i].TargetID() < cs[j].TargetID() })
	for _, c := range cs {
		fm, owner, rendered, err := ownerMap(ctx, l.s, c, sens)
		if err != nil {
			r.err = fmt.Errorf("shot: locating a cross-site frame: %w", err)
			return r
		}
		rel := map[cdproto.BackendNodeID]bool{}
		if owner != 0 {
			t.ancestors(owner, rel)
		}
		r.children = append(r.children, childFrame{s: c, m: fm, owner: rel, turned: t.transformed(owner), rendered: rendered})
	}
	return r
}

func dropSubtree(s *cdp.Session, kids func(*cdp.Session) []*cdp.Session, fields map[target.SessionID][]cdproto.BackendNodeID) {
	delete(fields, s.ID())
	for _, c := range kids(s) {
		dropSubtree(c, kids, fields)
	}
}

// measureLevel returns the regions of one session in top-level viewport
// coordinates, what in the session and its parents can move them (see
// scope), and the session's node tree.
func measureLevel(ctx context.Context, l level, sens Sensitive, flagged []cdproto.BackendNodeID) ([]Region, scopes, *tree, error) {
	type node struct {
		id   cdproto.BackendNodeID
		kind string
	}
	var nodes []node
	found, t, err := detect(ctx, l.s, !sens.NoDetect)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, f := range found {
		nodes = append(nodes, node{f.id, f.kind})
	}
	for _, id := range flagged {
		nodes = append(nodes, node{id, KindFlagged})
	}
	var out []Region
	sc := scopes{}
	add := func(kind string, q Polygon, ids ...cdproto.BackendNodeID) {
		p := mapChain(q, l.chain)
		if len(p) == 0 {
			return
		}
		out = append(out, Region{Kind: kind, Poly: p})
		local := sc.get(l.s)
		for _, id := range ids {
			t.relatives(id, local.related)
			local.transformed = local.transformed || t.transformed(id)
		}
		sc.noteChain(l, q, true)
	}
	if sens.Match != nil {
		polys, ids, err := matchLevel(ctx, l, sens)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, q := range polys {
			add(KindMatched, q, ids...)
		}
	}
	for _, n := range nodes {
		quads, err := contentQuads(ctx, l.s, n.id)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, q := range quads {
			add(n.kind, q, n.id)
		}
	}
	return out, sc, t, nil
}

// contentQuads returns the node's quads in its session's viewport, or none
// when the node is gone or not rendered.
func contentQuads(ctx context.Context, s *cdp.Session, id cdproto.BackendNodeID) ([]Polygon, error) {
	res, err := cdproto.Call(ctx, s, dom.GetContentQuads, dom.GetContentQuadsParams{BackendNodeID: id})
	if err != nil {
		if notRendered(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Polygon
	for _, q := range res.Quads {
		if p := quadPolygon(q); p != nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// notRendered reports whether err says the node is gone or has no layout.
func notRendered(err error) bool {
	var pe *cdp.ProtocolError
	if !errors.As(err, &pe) {
		return false
	}
	m := strings.ToLower(pe.Message)
	return strings.Contains(m, "no node") || strings.Contains(m, "could not compute") ||
		strings.Contains(m, "not rendered") || strings.Contains(m, "node not found")
}

const jsViewportSize = `function(){return [innerWidth, innerHeight]}`

// ownerMap returns the map of the cross-site frame of session child into
// its parent's viewport, and the backend id of the frame's owner element in
// the parent (zero when unknown). rendered is false when the owner element
// has no box (display:none), so nothing of the frame is drawn.
func ownerMap(ctx context.Context, parent, child *cdp.Session, sens Sensitive) (frameMap, cdproto.BackendNodeID, bool, error) {
	owner, err := cdproto.Call(ctx, parent, dom.GetFrameOwner, dom.GetFrameOwnerParams{FrameID: cdproto.FrameID(child.TargetID())})
	if err != nil {
		if notRendered(err) || frameGone(err) {
			return frameMap{}, 0, false, nil
		}
		return frameMap{}, 0, false, err
	}
	box, err := cdproto.Call(ctx, parent, dom.GetBoxModel, dom.GetBoxModelParams{BackendNodeID: owner.BackendNodeID})
	if err != nil {
		if notRendered(err) {
			return frameMap{}, 0, false, nil
		}
		return frameMap{}, 0, false, err
	}
	if box.Model == nil || len(box.Model.Content) < 8 {
		return frameMap{}, 0, false, nil
	}
	c := box.Model.Content
	m := frameMap{
		o: Point{c[0], c[1]},
		a: Point{c[2] - c[0], c[3] - c[1]}, // top-left to top-right
		b: Point{c[6] - c[0], c[7] - c[1]}, // top-left to bottom-left
	}
	fctx, cancel := context.WithTimeout(ctx, sens.FrameTimeout)
	defer cancel()
	var size []float64
	if sens.Worlds != nil {
		if err := sens.Worlds.CallValue(fctx, child, "", jsViewportSize, nil, &size); err != nil {
			size = nil
		}
	}
	if len(size) == 2 && size[0] > 0 && size[1] > 0 {
		m.w, m.h = size[0], size[1]
	} else if lm, err := cdproto.Call(fctx, child, page.GetLayoutMetrics, cdproto.Empty{}); err == nil && lm.CSSLayoutViewport != nil &&
		lm.CSSLayoutViewport.ClientWidth > 0 && lm.CSSLayoutViewport.ClientHeight > 0 {
		m.w, m.h = float64(lm.CSSLayoutViewport.ClientWidth), float64(lm.CSSLayoutViewport.ClientHeight)
	} else {
		// Unknown viewport size: assume an untransformed frame.
		m.w, m.h = hypot(m.a), hypot(m.b)
	}
	if m.w <= 0 || m.h <= 0 {
		return frameMap{}, 0, false, nil
	}
	return m, owner.BackendNodeID, true, nil
}

func frameGone(err error) bool {
	var pe *cdp.ProtocolError
	if !errors.As(err, &pe) {
		return false
	}
	m := strings.ToLower(pe.Message)
	return strings.Contains(m, "frame") && (strings.Contains(m, "not found") || strings.Contains(m, "no frame"))
}

// detected is one sensitive node found by detect.
type detected struct {
	id   cdproto.BackendNodeID
	kind string
}

// snapshotResult is the part of DOMSnapshot.captureSnapshot that detect
// reads. Input values are never decoded.
type snapshotResult struct {
	Documents []snapshotDoc `json:"documents"`
	Strings   []string      `json:"strings"`
}

type snapshotDoc struct {
	Nodes struct {
		ParentIndex          []int64   `json:"parentIndex"`
		NodeName             []int64   `json:"nodeName"`
		BackendNodeID        []int64   `json:"backendNodeId"`
		Attributes           [][]int64 `json:"attributes"`
		ContentDocumentIndex struct {
			Index []int64 `json:"index"`
			Value []int64 `json:"value"`
		} `json:"contentDocumentIndex"`
	} `json:"nodes"`
	Layout struct {
		NodeIndex []int64   `json:"nodeIndex"`
		Styles    [][]int64 `json:"styles"`
	} `json:"layout"`
}

// detect finds the sensitive elements that are rendered in session s
// (its main frame, same-site frames and shadow trees, open or closed),
// in document order, unless find is false. It also returns the node tree of
// the session, which says what can move them.
func detect(ctx context.Context, s *cdp.Session, find bool) ([]detected, *tree, error) {
	var res snapshotResult
	err := s.Call(ctx, "DOMSnapshot.captureSnapshot", map[string]any{
		"computedStyles": snapshotStyles,
	}, &res)
	if err != nil {
		return nil, nil, err
	}
	t := buildTree(&res)
	if !find {
		return nil, t, nil
	}
	str := func(i int64) string {
		if i >= 0 && int(i) < len(res.Strings) {
			return res.Strings[i]
		}
		return ""
	}
	var out []detected
	for _, d := range res.Documents {
		nodes := d.Nodes
		masked := map[int64]bool{}
		for li, ni := range d.Layout.NodeIndex {
			if li < len(d.Layout.Styles) && len(d.Layout.Styles[li]) > 0 {
				if v := str(d.Layout.Styles[li][0]); v != "" && v != "none" {
					masked[ni] = true
				}
			}
		}
		rendered := map[int64]bool{}
		for _, ni := range d.Layout.NodeIndex {
			rendered[ni] = true
		}
		for i := range nodes.NodeName {
			if !rendered[int64(i)] || i >= len(nodes.BackendNodeID) {
				continue
			}
			var attrs map[string]string
			if i < len(nodes.Attributes) && len(nodes.Attributes[i]) > 0 {
				a := nodes.Attributes[i]
				attrs = make(map[string]string, len(a)/2)
				for k := 0; k+1 < len(a); k += 2 {
					attrs[strings.ToLower(str(a[k]))] = str(a[k+1])
				}
			}
			kind := classify(str(nodes.NodeName[i]), attrs)
			if kind == "" && masked[int64(i)] {
				kind = KindMaskedText
			}
			if kind != "" {
				out = append(out, detected{cdproto.BackendNodeID(nodes.BackendNodeID[i]), kind})
			}
		}
	}
	return out, t, nil
}

// otpName matches names and ids of one-time-code fields.
var otpName = regexp.MustCompile(`(?i)(^|[^a-z])(otp|totp|hotp|mfa|2fa|passcode|pin|pincode|one[-_ ]?time[-_ ]?(code|pass(word)?)?|verification[-_ ]?code|verify[-_ ]?code|security[-_ ]?code|auth[-_ ]?code|sms[-_ ]?code|2sv|tfa)([^a-z]|$)`)

// passwordName matches names and ids of password fields: "password" or
// "passwd" anywhere ("newpassword", "login-password"), and "pwd", "pass",
// "pw" or "passphrase" as whole words.
var passwordName = regexp.MustCompile(`(?i)(password|passwd|passwort|(^|[^a-z])(pwd|pass|pw|passphrase|pword)([^a-z]|$))`)

// classify returns the kind of a sensitive element, or "".
func classify(name string, attrs map[string]string) string {
	if !strings.EqualFold(name, "input") {
		return ""
	}
	typ := strings.ToLower(strings.TrimSpace(attrs["type"]))
	ac := strings.ToLower(attrs["autocomplete"])
	switch {
	case typ == "password":
		return KindPassword
	case strings.Contains(ac, "current-password") || strings.Contains(ac, "new-password"):
		// Still a password after a "show password" toggle made it text.
		return KindPassword
	case strings.Contains(ac, "one-time-code"):
		return KindOTP
	}
	switch typ {
	case "", "text", "tel", "number", "search":
	default:
		return ""
	}
	// A password field that a "show password" toggle turned into text,
	// recognised by its name or id. When in doubt, mask.
	for _, k := range []string{"name", "id"} {
		if v := attrs[k]; v != "" && passwordName.MatchString(camelSplit(v)) {
			return KindPassword
		}
	}
	if ml, err := strconv.Atoi(strings.TrimSpace(attrs["maxlength"])); err == nil && ml == 1 {
		return KindOTP
	}
	for _, k := range []string{"name", "id", "aria-label", "placeholder"} {
		if v := attrs[k]; v != "" && otpName.MatchString(camelSplit(v)) {
			return KindOTP
		}
	}
	return ""
}

// camelSplit puts a space before each upper-case letter that follows a
// lower-case one, so "smsCode" reads as "sms Code".
func camelSplit(s string) string {
	var b strings.Builder
	prevLower := false
	for _, r := range s {
		if prevLower && r >= 'A' && r <= 'Z' {
			b.WriteByte(' ')
		}
		prevLower = r >= 'a' && r <= 'z'
		b.WriteRune(r)
	}
	return b.String()
}

func hypot(p Point) float64 { return math.Hypot(p.X, p.Y) }

// matchLevel asks Sensitive.Match about one session's layout snapshot and
// returns the boxes of the nodes it picked, in the session's viewport
// coordinates, with the backend ids of the picked nodes.
func matchLevel(ctx context.Context, l level, sens Sensitive) ([]Polygon, []cdproto.BackendNodeID, error) {
	styles := sens.Styles
	if styles == nil {
		styles = []string{}
	}
	snap, err := cdproto.Call(ctx, l.s, domsnapshot.CaptureSnapshot, domsnapshot.CaptureSnapshotParams{ComputedStyles: styles})
	if err != nil {
		return nil, nil, err
	}
	var out []Polygon
	var ids []cdproto.BackendNodeID
	for di, d := range snap.Documents {
		if d == nil || d.Nodes == nil {
			continue
		}
		picked := sens.Match(l.s, d, snap.Strings, di == 0)
		if len(picked) == 0 {
			continue
		}
		for _, i := range picked {
			if i >= 0 && i < len(d.Nodes.BackendNodeID) {
				ids = append(ids, d.Nodes.BackendNodeID[i])
			}
		}
		entries := matchEntries(d, snap.Strings, picked)
		if di == 0 {
			// The session's own document: its layout boxes are in document
			// coordinates of the same snapshot as the text, in device pixels.
			zoom, err := layoutZoom(ctx, l.s, d)
			if err != nil {
				return nil, nil, err
			}
			for _, r := range entryBoxes(d, entries) {
				r = Rect{(r.X - d.ScrollOffsetX) / zoom, (r.Y - d.ScrollOffsetY) / zoom, r.W / zoom, r.H / zoom}
				out = append(out, r.Polygon())
			}
			continue
		}
		// A same-site frame's document: each node drawing the text is
		// located through the browser, and one gone meanwhile fails the
		// measurement.
		for _, id := range entryNodes(d, entries) {
			quads, err := contentQuads(ctx, l.s, id)
			if err != nil {
				return nil, nil, err
			}
			if len(quads) == 0 {
				return nil, nil, errors.New("shot: a node showing sensitive text disappeared while it was located")
			}
			out = append(out, quads...)
		}
	}
	return out, ids, nil
}

// matchEntries returns the layout entries that draw the picked nodes of d,
// in order: each node's own entries, else those of its descendants (a
// shadow root, an element without a box of its own); an option or option
// group without a box is drawn by its list. A node drawn by nothing (not
// rendered) has none.
func matchEntries(d *domsnapshot.DocumentSnapshot, strs []string, picked []int) []int {
	nt := d.Nodes
	n := len(nt.ParentIndex)
	own := make(map[int][]int) // node -> layout entries
	if d.Layout != nil {
		for li, ni := range d.Layout.NodeIndex {
			own[int(ni)] = append(own[int(ni)], li)
		}
	}
	kids := make([][]int, n)
	for i := 0; i < n; i++ {
		if p := int(nt.ParentIndex[i]); p >= 0 && p < n && p != i {
			kids[p] = append(kids[p], i)
		}
	}
	entries := map[int]bool{}
	var walk func(i, depth int) bool
	walk = func(i, depth int) bool {
		found := false
		for _, li := range own[i] {
			entries[li], found = true, true
		}
		if found || depth > 256 {
			return found
		}
		for _, c := range kids[i] {
			if walk(c, depth+1) {
				found = true
			}
		}
		return found
	}
	isList := func(i int) bool {
		if i >= len(nt.NodeName) {
			return false
		}
		j := int(nt.NodeName[i])
		return j >= 0 && j < len(strs) && strings.EqualFold(strs[j], "select")
	}
	for _, i := range picked {
		if i < 0 || i >= n {
			continue
		}
		if walk(i, 0) {
			continue
		}
		// Not drawn itself: an option shows in its closed list's box.
		for a, hops := int(nt.ParentIndex[i]), 0; a >= 0 && a < n && hops < 4; a, hops = int(nt.ParentIndex[a]), hops+1 {
			if len(own[a]) > 0 {
				if isList(a) {
					for _, li := range own[a] {
						entries[li] = true
					}
				}
				break
			}
		}
	}
	if d.Layout == nil {
		return nil
	}
	var out []int
	for li := range d.Layout.NodeIndex {
		if entries[li] {
			out = append(out, li)
		}
	}
	return out
}

// entryBoxes returns the non-empty bounds of layout entries of d.
func entryBoxes(d *domsnapshot.DocumentSnapshot, entries []int) []Rect {
	var out []Rect
	for _, li := range entries {
		if li < 0 || li >= len(d.Layout.Bounds) || len(d.Layout.Bounds[li]) < 4 {
			continue
		}
		b := d.Layout.Bounds[li]
		if r := (Rect{b[0], b[1], b[2], b[3]}); !r.Empty() {
			out = append(out, r)
		}
	}
	return out
}

// entryNodes returns the backend ids of the nodes owning layout entries of
// d, each once.
func entryNodes(d *domsnapshot.DocumentSnapshot, entries []int) []cdproto.BackendNodeID {
	var out []cdproto.BackendNodeID
	seen := map[cdproto.BackendNodeID]bool{}
	for _, li := range entries {
		ni := int(d.Layout.NodeIndex[li])
		if ni < 0 || ni >= len(d.Nodes.BackendNodeID) {
			continue
		}
		if id := d.Nodes.BackendNodeID[ni]; !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// layoutZoom returns how many layout units of the snapshot document d of s
// make one CSS pixel (the device scale factor times the page zoom): the
// ratio of its content size to the CSS content size the browser reports.
// Width and height must agree, so a document resized meanwhile fails the
// measurement.
func layoutZoom(ctx context.Context, s *cdp.Session, d *domsnapshot.DocumentSnapshot) (float64, error) {
	lm, err := cdproto.Call(ctx, s, page.GetLayoutMetrics, cdproto.Empty{})
	if err != nil {
		return 0, err
	}
	cs := lm.CSSContentSize
	if cs == nil || cs.Width <= 0 || cs.Height <= 0 || d.ContentWidth <= 0 || d.ContentHeight <= 0 {
		return 0, errors.New("shot: the page's scale could not be read")
	}
	zw, zh := d.ContentWidth/cs.Width, d.ContentHeight/cs.Height
	if math.Abs(zw-zh) > 0.02*max(zw, zh) || zw <= 0 || math.IsInf(zw, 0) {
		return 0, errors.New("shot: the page changed size while it was measured")
	}
	return (zw + zh) / 2, nil
}
