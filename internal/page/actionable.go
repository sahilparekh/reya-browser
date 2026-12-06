package page

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/accessibility"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// actOpts says which actionability checks an action needs.
type actOpts struct {
	timeout  time.Duration
	hit      bool // the pointer must reach the element
	enabled  bool // the element must not be disabled
	force    bool // skip the stability and hit tests (never visibility)
	position *input.Point
}

// ready is an element that passed its checks, with where to put the pointer.
type ready struct {
	h     *handle
	quad  input.Quad
	point input.Point
}

// coveredFailFast is how many consecutive covered reads fail an action
// before its timeout, and the least time they must span.
const (
	stableGap       = 34 * time.Millisecond
	coveredFailFast = 3
	coveredMinSpan  = 300 * time.Millisecond
)

// actionable waits until the target is attached, visible, stable, enabled
// and (for pointer actions) receives the pointer, retrying until the
// timeout. Errors that waiting cannot fix (stale ref, ambiguous selector)
// return at once.
func (p *Page) actionable(ctx context.Context, sp spec, o actOpts) (*ready, error) {
	if o.timeout <= 0 {
		o.timeout = 5 * time.Second
	}
	if err := p.front(ctx); err != nil {
		return nil, err
	}
	start := time.Now()
	deadline := start.Add(o.timeout)
	var lastErr error
	covered, centered := 0, false
	var coveredSince time.Time
	for attempt := 0; ; attempt++ {
		rd, err, retry := p.tryActionable(ctx, sp, o, &centered)
		if err == nil && !o.force {
			// Check the box once more right before the caller acts: on a
			// slow machine the checks themselves take long enough for an
			// element to move.
			q, why, qerr := p.visibleQuad(ctx, rd.h, false)
			if qerr == nil && why == "" && !sameQuad(q, rd.quad) {
				err, retry = action.NotStable(rd.h.desc(), 0), true
			}
		}
		if err == nil {
			return rd, nil
		}
		if !retry {
			return nil, err
		}
		lastErr = err
		var nr routeErr
		if action.CodeOf(err) == action.CodeElementCovered && !errors.As(err, &nr) {
			if covered == 0 {
				coveredSince = time.Now()
			}
			covered++
			if covered >= coveredFailFast && time.Since(coveredSince) >= coveredMinSpan {
				return nil, err
			}
		} else {
			covered = 0
		}
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		wait := pollEvery
		if attempt > 5 {
			wait = 100 * time.Millisecond
		}
		if !sleep(ctx, wait) {
			if ctx.Err() != nil {
				return nil, lastErr
			}
		}
	}
}

// tryActionable runs the checks once. retry says whether waiting may help.
func (p *Page) tryActionable(ctx context.Context, sp spec, o actOpts, centered *bool) (*ready, error, bool) {
	h, err := p.resolve(ctx, sp)
	if err != nil {
		code := action.CodeOf(err)
		retry := code == action.CodeElementNotFound && sp.kind != kindRef
		if errors.Is(err, errNoNode) {
			return nil, p.notFound(sp), sp.kind != kindRef
		}
		return nil, err, retry
	}
	quad, why, err := p.visibleQuad(ctx, h, true)
	if err != nil {
		return nil, err, false
	}
	if why != "" {
		return nil, action.NotVisible(h.desc(), why), true
	}
	var area float64
	if err := p.callOn(ctx, h.sess, h.obj, jsClipArea, nil, &area); err != nil {
		return nil, err, false
	}
	if area < 4 {
		return nil, action.NotVisible(h.desc(), "clipped by an ancestor that hides overflow"), true
	}
	if !o.force {
		// Two frames apart (waited here: hidden tabs throttle page timers
		// and animation frames).
		if !sleep(ctx, stableGap) {
			return nil, ctx.Err(), false
		}
		q2, why, err := p.visibleQuad(ctx, h, false)
		if err != nil {
			return nil, err, false
		}
		if why != "" {
			return nil, action.NotVisible(h.desc(), why), true
		}
		if !sameQuad(quad, q2) {
			return nil, action.NotStable(h.desc(), 0), true
		}
		quad = q2
		// A busy machine may draw no frame between the two reads; a
		// running transition or animation that moves the element (or an
		// ancestor) says it is not at rest whatever the reads show.
		var moving bool
		if err := p.callOn(ctx, h.sess, h.obj, jsMoving, nil, &moving); err == nil && moving {
			return nil, action.NotStable(h.desc(), 0), true
		}
	}
	if o.enabled {
		var st struct {
			Disabled bool     `json:"disabled"`
			Required []string `json:"required"`
		}
		if err := p.callOn(ctx, h.sess, h.obj, jsEnabled, nil, &st); err != nil {
			return nil, err, false
		}
		if st.Disabled {
			// The labels come whole from the page: each is masked first and cut afterwards.
			for i, l := range st.Required {
				st.Required[i] = p.clip(l, 40)
			}
			return nil, action.NotEnabled(h.desc(), st.Required), true
		}
	}
	pt := quad.Center()
	if o.position != nil {
		x, y, _, _ := quad.Bounds()
		pt = input.Point{X: x + o.position.X, Y: y + o.position.Y}
	}
	if !o.hit || o.force {
		return &ready{h: h, quad: quad, point: pt}, nil, false
	}
	points := []input.Point{pt}
	if o.position == nil {
		x, y, w, hh := quad.Bounds()
		for _, f := range [][2]float64{{.25, .25}, {.75, .25}, {.25, .75}, {.75, .75}} {
			points = append(points, input.Point{X: x + w*f[0], Y: y + hh*f[1]})
		}
	}
	var blocker *hitBlocker
	for _, q := range points {
		ok, b, err := p.hitTest(ctx, h, q)
		if err != nil {
			return nil, err, false
		}
		if ok {
			if h.sess.ID() != p.s.ID() {
				routed, err := p.pointerRouted(ctx, h, q)
				if err != nil {
					return nil, err, false
				}
				if !routed {
					return nil, notRouted(h), true
				}
			}
			return &ready{h: h, quad: quad, point: q}, nil, false
		}
		if blocker == nil {
			blocker = b
		}
	}
	if !*centered {
		// Sticky headers and footers often cover an element scrolled just
		// into view; center it once before calling it covered.
		*centered = true
		_ = p.callOn(ctx, h.sess, h.obj, jsCenter, nil, nil)
		return nil, action.New(action.CodeElementCovered, h.desc()+" is covered", "Retrying after centering."), true
	}
	return nil, p.coveredErr(ctx, h, blocker), true
}

func sameQuad(a, b input.Quad) bool {
	for i := range a {
		if math.Abs(a[i]-b[i]) > 0.5 {
			return false
		}
	}
	return true
}

// visibleQuad scrolls the element into view (optionally) and returns its
// first content quad with a usable area inside the viewport, in top-level
// viewport coordinates. why says why there is none.
func (p *Page) visibleQuad(ctx context.Context, h *handle, scroll bool) (input.Quad, string, error) {
	if scroll {
		if _, err := cdproto.Call(ctx, h.sess, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{
			BackendNodeID: cdproto.BackendNodeID(h.key.Backend)}); err != nil {
			var pe *cdp.ProtocolError
			if errors.As(err, &pe) {
				if strings.Contains(pe.Message, "layout") || strings.Contains(pe.Message, "visible") {
					return input.Quad{}, "not rendered (display none or detached)", nil
				}
				if strings.Contains(pe.Message, "No node") {
					return input.Quad{}, "", action.StaleRemoved(h.label())
				}
			}
			return input.Quad{}, "", err
		}
	}
	chain, err := p.frameChain(ctx, h.sess, scroll)
	if err != nil {
		return input.Quad{}, "", err
	}
	res, err := cdproto.Call(ctx, h.sess, dom.GetContentQuads, dom.GetContentQuadsParams{BackendNodeID: cdproto.BackendNodeID(h.key.Backend)})
	if err != nil {
		var pe *cdp.ProtocolError
		if errors.As(err, &pe) && strings.Contains(pe.Message, "layout") {
			return input.Quad{}, "not rendered", nil
		}
		return input.Quad{}, "", err
	}
	if len(res.Quads) == 0 {
		return input.Quad{}, "no box", nil
	}
	vw, vh := p.viewport(ctx)
	why := "zero size"
	for _, q := range res.Quads {
		if len(q) < 8 {
			continue
		}
		var qq input.Quad
		copy(qq[:], q)
		for i := 0; i < 4; i++ {
			pt := mapOut(chain, input.Point{X: qq[2*i], Y: qq[2*i+1]})
			qq[2*i], qq[2*i+1] = pt.X, pt.Y
		}
		if qq.Area() < 4 {
			continue
		}
		x, y, w, hh := qq.Bounds()
		if x+w <= 0 || y+hh <= 0 || x >= vw || y >= vh {
			why = "off-screen"
			continue
		}
		return qq, "", nil
	}
	return input.Quad{}, why, nil
}

// viewport returns the top-level viewport size.
func (p *Page) viewport(ctx context.Context) (float64, float64) {
	lm, err := cdproto.Call(ctx, p.s, page.GetLayoutMetrics, cdproto.Empty{})
	if err != nil || lm.CSSLayoutViewport == nil {
		return 1e9, 1e9
	}
	return float64(lm.CSSLayoutViewport.ClientWidth), float64(lm.CSSLayoutViewport.ClientHeight)
}

// frameMap maps a cross-site frame's viewport into its parent's viewport:
// the frame's content box is an affine image (scale, rotation, zoom) of the
// frame viewport, so a point (x, y) of the frame lands at o + a*x/w + b*y/h,
// where o, a and b come from three corners of the owner's content quad.
type frameMap struct {
	o, a, b input.Point
	w, h    float64
}

func (m frameMap) out(pt input.Point) input.Point {
	u, v := pt.X/m.w, pt.Y/m.h
	return input.Point{X: m.o.X + m.a.X*u + m.b.X*v, Y: m.o.Y + m.a.Y*u + m.b.Y*v}
}

// in is the inverse of out; ok is false for a degenerate (flat) frame.
func (m frameMap) in(pt input.Point) (input.Point, bool) {
	det := m.a.X*m.b.Y - m.a.Y*m.b.X
	if math.Abs(det) < 1e-9 {
		return input.Point{}, false
	}
	dx, dy := pt.X-m.o.X, pt.Y-m.o.Y
	u := (dx*m.b.Y - dy*m.b.X) / det
	v := (m.a.X*dy - m.a.Y*dx) / det
	return input.Point{X: u * m.w, Y: v * m.h}, true
}

const jsViewportSize = `function(){return [innerWidth, innerHeight]}`

// ownerMap returns the map of the cross-site frame of session child into
// its parent session's viewport. owner is the iframe element in parent.
func (p *Page) ownerMap(ctx context.Context, parent, child *cdp.Session, scroll bool) (frameMap, cdproto.BackendNodeID, error) {
	owner, err := cdproto.Call(ctx, parent, dom.GetFrameOwner, dom.GetFrameOwnerParams{FrameID: cdproto.FrameID(child.TargetID())})
	if err != nil {
		return frameMap{}, 0, err
	}
	if scroll {
		_, _ = cdproto.Call(ctx, parent, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{BackendNodeID: owner.BackendNodeID})
	}
	box, err := cdproto.Call(ctx, parent, dom.GetBoxModel, dom.GetBoxModelParams{BackendNodeID: owner.BackendNodeID})
	if err != nil {
		return frameMap{}, 0, err
	}
	if box.Model == nil || len(box.Model.Content) < 8 {
		return frameMap{}, 0, action.New(action.CodeFrameDetached, "the frame has no box", "Take a snapshot and retry.")
	}
	c := box.Model.Content
	m := frameMap{
		o: input.Point{X: c[0], Y: c[1]},
		a: input.Point{X: c[2] - c[0], Y: c[3] - c[1]}, // top-left to top-right
		b: input.Point{X: c[6] - c[0], Y: c[7] - c[1]}, // top-left to bottom-left
	}
	var size []float64
	if err := p.o.Worlds.CallValue(ctx, child, "", jsViewportSize, nil, &size); err == nil && len(size) == 2 && size[0] > 0 && size[1] > 0 {
		m.w, m.h = size[0], size[1]
	} else if lm, err := cdproto.Call(ctx, child, page.GetLayoutMetrics, cdproto.Empty{}); err == nil && lm.CSSLayoutViewport != nil &&
		lm.CSSLayoutViewport.ClientWidth > 0 && lm.CSSLayoutViewport.ClientHeight > 0 {
		m.w, m.h = float64(lm.CSSLayoutViewport.ClientWidth), float64(lm.CSSLayoutViewport.ClientHeight)
	} else {
		// Unknown viewport size: assume an untransformed frame.
		m.w, m.h = math.Hypot(m.a.X, m.a.Y), math.Hypot(m.b.X, m.b.Y)
	}
	return m, owner.BackendNodeID, nil
}

// frameChain returns the maps from session s up to the top-level page,
// innermost first (none for the page itself and same-site frames, whose
// quads Chrome already reports in top-level coordinates).
func (p *Page) frameChain(ctx context.Context, s *cdp.Session, scroll bool) ([]frameMap, error) {
	var out []frameMap
	for s != p.s && s.ID() != p.s.ID() {
		parent := s.Parent()
		if parent == nil || parent.ID() == "" {
			break
		}
		// Each map is local to its parent, so the order of the scrolls
		// does not change it.
		m, _, err := p.ownerMap(ctx, parent, s, scroll)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
		s = parent
	}
	return out, nil
}

func mapOut(chain []frameMap, pt input.Point) input.Point {
	for _, m := range chain {
		pt = m.out(pt)
	}
	return pt
}

// hitBlocker is the element that received a hit test instead of the target.
type hitBlocker struct {
	sess    *cdp.Session
	frame   string
	backend cdproto.BackendNodeID
}

// hitTest reports whether a pointer at pt (top-level viewport) reaches the
// element. Through cross-site frames it hit-tests each level, mapping the
// point into the frame's own coordinates.
func (p *Page) hitTest(ctx context.Context, h *handle, pt input.Point) (bool, *hitBlocker, error) {
	chain := []*cdp.Session{h.sess}
	for s := h.sess; s.ID() != p.s.ID(); {
		par := s.Parent()
		if par == nil || par.ID() == "" {
			break
		}
		chain = append([]*cdp.Session{par}, chain...)
		s = par
	}
	local := pt
	f := false
	for i, s := range chain {
		// The hit test takes document coordinates: add the scroll offset.
		sx, sy := 0.0, 0.0
		if lm, err := cdproto.Call(ctx, s, page.GetLayoutMetrics, cdproto.Empty{}); err == nil && lm.CSSLayoutViewport != nil {
			sx, sy = float64(lm.CSSLayoutViewport.PageX), float64(lm.CSSLayoutViewport.PageY)
		}
		res, err := cdproto.Call(ctx, s, dom.GetNodeForLocation, dom.GetNodeForLocationParams{
			X: int64(math.Round(local.X + sx)), Y: int64(math.Round(local.Y + sy)), IncludeUserAgentShadowDOM: &f, IgnorePointerEventsNone: &f,
		})
		if err != nil {
			var pe *cdp.ProtocolError
			if errors.As(err, &pe) && strings.Contains(pe.Message, "No node") {
				return false, nil, nil
			}
			return false, nil, err
		}
		if i < len(chain)-1 {
			m, owner, err := p.ownerMap(ctx, s, chain[i+1], false)
			if err != nil {
				return false, nil, err
			}
			if res.BackendNodeID != owner {
				return false, &hitBlocker{sess: s, frame: string(res.FrameID), backend: res.BackendNodeID}, nil
			}
			in, ok := m.in(local)
			if !ok {
				return false, nil, nil
			}
			local = in
			continue
		}
		b := &hitBlocker{sess: s, frame: string(res.FrameID), backend: res.BackendNodeID}
		if res.BackendNodeID == cdproto.BackendNodeID(h.key.Backend) {
			return true, nil, nil
		}
		if string(res.FrameID) != "" && string(res.FrameID) != h.key.FrameID {
			return false, b, nil
		}
		recv, err := p.resolveNode(ctx, s, snapshot.NodeKey{FrameID: h.key.FrameID, LoaderID: h.key.LoaderID, Backend: int64(res.BackendNodeID)})
		if err != nil {
			if errors.Is(err, errNoNode) {
				return false, b, nil
			}
			return false, nil, err
		}
		var ok bool
		if err := p.callOn(ctx, h.sess, h.obj, jsAccepts, []any{recv}, &ok); err != nil {
			return false, nil, err
		}
		if ok {
			return true, nil, nil
		}
		return false, b, nil
	}
	return false, nil, nil
}

// jsArmRoute starts (or restarts) recording the pointer moves the
// element's document receives. The listeners live in the isolated world:
// the page cannot see them, and they see the events the page does (both
// kinds, so a page that stops one of them early does not hide the move).
const jsArmRoute = `function(){
var w=this.ownerDocument.defaultView,st=w.__route;
if(!st){st=w.__route={n:0,t:null};var f=function(e){st.n++;var p=e.composedPath();st.t=p.length?p[0]:e.target};
w.addEventListener('pointermove',f,true);w.addEventListener('mousemove',f,true)}
st.n=0;st.t=null}`

// jsRouteSeen reports, since jsArmRoute: 0 when no pointer move arrived, 1
// when the last one landed on the element (or a label of it, as jsAccepts
// accepts), 2 when it landed elsewhere.
const jsRouteSeen = `function(){
var st=this.ownerDocument.defaultView.__route;if(!st||!st.n)return 0;
var t=this,r=st.t;
for(var n=r;n;n=n.parentNode||n.host){if(n===t)return 1}
for(var m=r;m;m=m.parentNode||m.host){if(m.tagName==='LABEL'&&m.control===t)return 1}
return 2}`

// routeGrace is how long the element's document may take to see the move
// after the browser acknowledged it.
const routeGrace = 150 * time.Millisecond

// pointerRouted moves the pointer to pt (top-level viewport) and reports
// whether the element's own document received that move on the element.
// hitTest asks each frame's renderer, which answers from its own layout;
// but the browser picks the process that receives input to a cross-site
// frame from what the frames last drew. Until the frame has drawn where
// its layout puts it (just after the tab became visible, or after the
// frame moved, on a busy machine), input at pt goes to the frame's owner
// element in the parent and is lost, though every DOM hit test passes.
// Hover state cannot tell: a frame that took the pointer before the tab
// was hidden still shows it hovered.
func (p *Page) pointerRouted(ctx context.Context, h *handle, pt input.Point) (bool, error) {
	// What the browser routes by can be stale (drawn before the tab was
	// hidden) and right for a moment before the frames redraw without the
	// child: probe only after every frame up the chain drew afresh.
	if drawn, err := p.framesDrawn(ctx, h); err != nil || !drawn {
		return false, err
	}
	if err := p.callOn(ctx, h.sess, h.obj, jsArmRoute, nil, nil); err != nil {
		return false, err
	}
	// The probe is one move straight to the point: a humanized path would first cross the page
	// around the frame, and send nothing at all when the pointer already rests there.
	if err := p.drv.Move(WithInputMode(ctx, input.ModeOff), p.s, pt, 0); err != nil {
		return false, err
	}
	deadline := time.Now().Add(routeGrace)
	for {
		var seen int
		if err := p.callOn(ctx, h.sess, h.obj, jsRouteSeen, nil, &seen); err != nil {
			return false, err
		}
		if seen != 0 || time.Now().After(deadline) {
			return seen == 1, nil
		}
		if !sleep(ctx, 15*time.Millisecond) {
			return false, ctx.Err()
		}
	}
}

// jsDrawn resolves after the document drew two frames: one that started
// after the call, and the next.
const jsDrawn = `function(){return new Promise(function(r){requestAnimationFrame(function(){requestAnimationFrame(function(){r(true)})})})}`

// drawTimeout bounds the wait for a frame to draw; a busy machine may take
// long, and the action retries until its own deadline.
const drawTimeout = time.Second

// framesDrawn waits until the element's document and each document up to
// the page drew a frame, and reports false if one did not in drawTimeout.
func (p *Page) framesDrawn(ctx context.Context, h *handle) (bool, error) {
	for s := h.sess; s != nil; {
		dctx, cancel := context.WithTimeout(ctx, drawTimeout)
		var err error
		if s == h.sess {
			err = p.callOn(dctx, s, h.obj, jsDrawn, nil, nil)
		} else {
			err = p.o.Worlds.CallValue(dctx, s, "", jsDrawn, nil, nil)
		}
		cancel()
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return false, nil
			}
			return false, err
		}
		if s.ID() == p.s.ID() {
			break
		}
		par := s.Parent()
		if par == nil || par.ID() == "" {
			break
		}
		s = par
	}
	return true, nil
}

// routeErr marks an element that passes the hit test but that pointer
// input does not reach yet; it is not a cover that fails fast.
type routeErr struct{ err *action.Error }

func (e routeErr) Error() string { return e.err.Error() }
func (e routeErr) Unwrap() error { return e.err }

func notRouted(h *handle) error {
	return routeErr{action.New(action.CodeElementCovered,
		h.desc()+" does not receive the pointer: input at its position still goes to the page around its frame",
		"The frame has not started taking input there yet; wait a moment, then retry "+h.label()+".")}
}

var dismissRE = regexp.MustCompile(`(?i)\b(accept|agree|allow|ok|okay|close|dismiss|got it|continue|reject|decline|no thanks|confirm)\b|^[×✕x]$`)

// anonymousRole reports roles that tell an agent nothing about an element.
func anonymousRole(role string) bool {
	switch role {
	case "", "none", "presentation", "generic", "StaticText", "InlineTextBox", "Iframe", "IframePresentational":
		return true
	}
	return false
}

// coveredErr names what covers an element, with a ref so the agent can act
// on it: the covering control itself, or a dismiss button of the dialog or
// banner it belongs to.
func (p *Page) coveredErr(ctx context.Context, h *handle, b *hitBlocker) error {
	if b == nil {
		return action.Covered(h.desc(), h.label(), "another element", "", "")
	}
	yes := true
	res, err := cdproto.Call(ctx, b.sess, accessibility.GetPartialAXTree, accessibility.GetPartialAXTreeParams{
		BackendNodeID: b.backend, FetchRelatives: &yes})
	if err != nil {
		return action.Covered(h.desc(), h.label(), "another element", "", "")
	}
	byID := map[accessibility.NodeID]*accessibility.Node{}
	var start *accessibility.Node
	for _, n := range res.Nodes {
		byID[n.NodeID] = n
		if n.BackendDOMNodeID == b.backend && start == nil {
			start = n
		}
	}
	var named, container *accessibility.Node
	for n := start; n != nil; n = byID[n.ParentID] {
		if n.Ignored {
			continue
		}
		role := axStr(n.Role)
		if role == "RootWebArea" || role == "WebArea" {
			break
		}
		if named == nil && (isControlRole(role) || (axStr(n.Name) != "" && !anonymousRole(role))) {
			named = n
		}
		if role == "dialog" || role == "alertdialog" || role == "banner" || role == "region" || role == "contentinfo" {
			container = n
			break
		}
		if n.ParentID == "" {
			break
		}
	}
	frame := b.frame
	if frame == "" {
		frame = string(b.sess.TargetID())
	}
	loader, _, _, _ := frameDoc(ctx, b.sess, frame)
	mint := func(n *accessibility.Node) (string, string) {
		role, name := axStr(n.Role), p.seenName(axStr(n.Name))
		ref := p.reg.AssignKey(snapshot.NodeKey{FrameID: frame, LoaderID: loader, Backend: int64(n.BackendDOMNodeID)},
			string(b.sess.ID()), role, name)
		return action.Describe(refLabelOf(ref), role, name), refLabelOf(ref)
	}
	containerDesc := ""
	if container != nil {
		containerDesc = strings.TrimSpace(axStr(container.Role) + " " + quoteIf(p.seenName(axStr(container.Name))))
	}
	if named != nil && isControlRole(axStr(named.Role)) {
		d, ref := mint(named)
		return action.Covered(h.desc(), h.label(), d, ref, containerDesc)
	}
	// The pointer landed on a banner or dialog body: offer its dismiss button.
	scope := container
	if scope == nil {
		scope = named
	}
	if scope != nil {
		if t, err := p.capture(ctx); err == nil {
			key := snapshot.NodeKey{FrameID: frame, LoaderID: loader, Backend: int64(scope.BackendDOMNodeID)}
			if n := t.Find(func(n *snapshot.Node) bool { return n.Key == key }); n != nil {
				if btn := dismissButton(n); btn != nil {
					ref := p.reg.Assign(btn, 0)
					return action.Covered(h.desc(), h.label(),
						action.Describe(refLabelOf(ref), snapshot.DisplayRole(btn), p.seenName(btn.Name)), refLabelOf(ref), containerDesc)
				}
			}
		}
		d, ref := mint(scope)
		return action.Covered(h.desc(), h.label(), d, ref, "")
	}
	if start != nil {
		d, ref := mint(start)
		return action.Covered(h.desc(), h.label(), d, ref, "")
	}
	return action.Covered(h.desc(), h.label(), "another element", "", "")
}

func quoteIf(s string) string {
	if s == "" {
		return ""
	}
	return `"` + s + `"`
}

func isControlRole(role string) bool {
	switch role {
	case "button", "link", "checkbox", "radio", "switch", "menuitem", "tab", "textbox", "combobox", "option":
		return true
	}
	return false
}

// dismissButton finds the control that most likely closes a banner or
// dialog: one named accept/close/OK…, else its first control.
func dismissButton(n *snapshot.Node) *snapshot.Node {
	var first, best *snapshot.Node
	var walk func(x *snapshot.Node)
	walk = func(x *snapshot.Node) {
		if best != nil {
			return
		}
		if x.Interactive && x.Visible && !x.Key.IsZero() {
			if first == nil {
				first = x
			}
			if dismissRE.MatchString(strings.TrimSpace(x.Name)) {
				best = x
				return
			}
		}
		for _, c := range x.Children {
			walk(c)
		}
	}
	walk(n)
	if best != nil {
		return best
	}
	return first
}
