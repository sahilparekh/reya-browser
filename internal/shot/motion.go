package shot

import (
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Motion.
//
// Comparing where the sensitive areas are before and after the browser
// captures cannot see motion that comes back: a field that slides away and
// back, or toggles between two places, can sit at the same place in both
// measurements while the captured frame shows it elsewhere. Measurements
// and captures are not tied to one frame (the capture may or may not draw a
// new one, and a busy renderer stretches the time between them), so how
// often that happens depends on scheduling.
//
// So while a page with sensitive areas is captured, the browser is also
// asked what moved, in every session whose content can move one of them:
//
//   - Layout shifts (PerformanceTimeline): the browser reports every drawn
//     frame in which an element's layout position changed by more than a
//     few pixels, naming the elements. Any report that names a node holding,
//     inside or around a sensitive area, or that may have left such a node
//     out, means the area moved. This catches motion by script (timers,
//     animation frames) and by animated layout properties, frame by frame.
//   - Animations (the Animation domain): when watching starts the browser
//     lists every running CSS animation, CSS transition and Web Animation,
//     and then every one that starts. One on such a node that animates
//     anything but colours or opacity means the area may have moved. This
//     catches transforms, which never count as layout shifts.
//   - When such a node is drawn with a transform, which script can change
//     without either report, the areas are measured twice more, at random
//     moments around the capture.
//
// Neither the reports nor the extra measurements change anything the page
// can observe: no script runs in the page's world and no emulation is set.
// Pages without sensitive areas pay nothing for this.

// snapshotStyles are the computed styles detect reads, in this order.
var snapshotStyles = []string{"-webkit-text-security", "transform", "translate", "rotate", "scale"}

// tree is the node hierarchy of one session's layout snapshot, by backend
// id, joined across its same-site frames: a frame's document hangs under
// its owner element.
type tree struct {
	parent map[cdproto.BackendNodeID]cdproto.BackendNodeID
	kids   map[cdproto.BackendNodeID][]cdproto.BackendNodeID
	turned map[cdproto.BackendNodeID]bool // laid out with a transform
}

func buildTree(res *snapshotResult) *tree {
	t := &tree{
		parent: map[cdproto.BackendNodeID]cdproto.BackendNodeID{},
		kids:   map[cdproto.BackendNodeID][]cdproto.BackendNodeID{},
		turned: map[cdproto.BackendNodeID]bool{},
	}
	str := func(i int64) string {
		if i >= 0 && int(i) < len(res.Strings) {
			return res.Strings[i]
		}
		return ""
	}
	owner := map[int]cdproto.BackendNodeID{} // document index -> owner element
	for _, d := range res.Documents {
		cdi, ids := d.Nodes.ContentDocumentIndex, d.Nodes.BackendNodeID
		for k, ni := range cdi.Index {
			if k < len(cdi.Value) && ni >= 0 && int(ni) < len(ids) {
				owner[int(cdi.Value[k])] = cdproto.BackendNodeID(ids[ni])
			}
		}
	}
	for di, d := range res.Documents {
		ids := d.Nodes.BackendNodeID
		for i, pi := range d.Nodes.ParentIndex {
			if i >= len(ids) {
				break
			}
			var p cdproto.BackendNodeID
			switch o, ok := owner[di]; {
			case pi >= 0 && int(pi) < len(ids) && int(pi) != i:
				p = cdproto.BackendNodeID(ids[pi])
			case pi < 0 && ok:
				p = o
			default:
				continue
			}
			c := cdproto.BackendNodeID(ids[i])
			t.parent[c] = p
			t.kids[p] = append(t.kids[p], c)
		}
		for li, ni := range d.Layout.NodeIndex {
			if li >= len(d.Layout.Styles) || ni < 0 || int(ni) >= len(ids) {
				continue
			}
			st := d.Layout.Styles[li]
			for k := 1; k < len(st) && k < len(snapshotStyles); k++ {
				if v := str(st[k]); v != "" && v != "none" {
					t.turned[cdproto.BackendNodeID(ids[ni])] = true
				}
			}
		}
	}
	return t
}

// maxDepth bounds walks up the tree; maxRelatives bounds the descendants
// added for one node.
const (
	maxDepth     = 4096
	maxRelatives = 4096
)

// ancestors adds id and its ancestors to into.
func (t *tree) ancestors(id cdproto.BackendNodeID, into map[cdproto.BackendNodeID]bool) {
	into[id] = true
	if t == nil {
		return
	}
	for n, hops := id, 0; hops < maxDepth; hops++ {
		p, ok := t.parent[n]
		if !ok || p == n {
			return
		}
		into[p] = true
		n = p
	}
}

// relatives adds id, its ancestors and its descendants to into: the nodes
// whose motion moves what id draws.
func (t *tree) relatives(id cdproto.BackendNodeID, into map[cdproto.BackendNodeID]bool) {
	t.ancestors(id, into)
	if t == nil {
		return
	}
	stack, n := []cdproto.BackendNodeID{id}, 0
	for len(stack) > 0 && n < maxRelatives {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, k := range t.kids[c] {
			if !into[k] {
				into[k] = true
				n++
				stack = append(stack, k)
			}
		}
	}
}

// transformed reports whether id or an ancestor is drawn with a transform.
func (t *tree) transformed(id cdproto.BackendNodeID) bool {
	if t == nil {
		return false
	}
	for n, hops := id, 0; hops < maxDepth; hops++ {
		if t.turned[n] {
			return true
		}
		p, ok := t.parent[n]
		if !ok || p == n {
			return false
		}
		n = p
	}
	return false
}

// scope is what, in one session, can move a sensitive area: the nodes that
// hold, draw or contain one (related), and where the areas are in the
// session's own viewport.
type scope struct {
	s           *cdp.Session
	boxes       []Rect
	related     map[cdproto.BackendNodeID]bool
	transformed bool
}

type scopes map[target.SessionID]*scope

func (sc scopes) get(s *cdp.Session) *scope {
	p := sc[s.ID()]
	if p == nil {
		p = &scope{s: s, related: map[cdproto.BackendNodeID]bool{}}
		sc[s.ID()] = p
	}
	return p
}

// noteChain records the area q (in l's viewport) in l's session, when self
// is set, and in every session whose frames hold l, with the frames' owner
// elements.
func (sc scopes) noteChain(l level, q Polygon, self bool) {
	if self {
		p := sc.get(l.s)
		p.boxes = append(p.boxes, q.Bounds())
	}
	for i := range l.chain {
		if i >= len(l.up) {
			return
		}
		if q = mapChain(q, l.chain[i:i+1]); len(q) == 0 {
			return
		}
		p := sc.get(l.up[i])
		p.boxes = append(p.boxes, q.Bounds())
		if i < len(l.owners) {
			for id := range l.owners[i] {
				p.related[id] = true
			}
		}
		if i < len(l.turned) && l.turned[i] {
			p.transformed = true
		}
	}
}

func (sc scopes) merge(o scopes) {
	for id, p := range o {
		q := sc[id]
		if q == nil {
			sc[id] = &scope{s: p.s, boxes: append([]Rect(nil), p.boxes...), related: maps(p.related), transformed: p.transformed}
			continue
		}
		q.boxes = append(q.boxes, p.boxes...)
		for n := range p.related {
			q.related[n] = true
		}
		q.transformed = q.transformed || p.transformed
	}
}

func maps(m map[cdproto.BackendNodeID]bool) map[cdproto.BackendNodeID]bool {
	out := make(map[cdproto.BackendNodeID]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// moves reports whether some region of m can move with the page (caller
// Rects are fixed to the page and cannot).
func (m *Measurement) moves() bool { return m != nil && len(m.scopes) > 0 }

// transformed reports whether a node holding a region is drawn with a
// transform.
func (m *Measurement) transformed() bool {
	if m == nil {
		return false
	}
	for _, p := range m.scopes {
		if p.transformed {
			return true
		}
	}
	return false
}

// Event names.
const (
	evShift       = "PerformanceTimeline.timelineEventAdded"
	evAnimStarted = "Animation.animationStarted"
	evAnimUpdated = "Animation.animationUpdated"
)

// eventBuf is the subscription buffer of each watched event: enough for
// the browser's replay of buffered layout shifts and running animations.
// A subscription that overflows counts as motion.
const eventBuf = 4096

// enabled counts the watches of each session, so the browser's reports are
// turned off only by the last one to finish.
var enabled = struct {
	sync.Mutex
	n map[*cdp.Session]int
}{n: map[*cdp.Session]int{}}

// watched is one session of a watch.
type watched struct {
	s                       *cdp.Session
	shifts, started, update *cdp.Subscription
	dropped                 uint64
	since                   float64 // page clock, epoch seconds: earlier shifts are history
	top                     bool
	on                      bool
}

// watch follows the browser's reports of motion in some sessions for one
// capture attempt.
type watch struct {
	o       Options
	ws      map[target.SessionID]*watched
	stopped bool
	beyond  bool // the capture enlarged the page's view (captureBeyondViewport)
}

// startWatch asks the browser for motion reports in every session of m's
// scopes.
func startWatch(ctx context.Context, s *cdp.Session, o Options, m *Measurement) (*watch, error) {
	w := &watch{o: o, ws: map[target.SessionID]*watched{}}
	ids := make([]string, 0, len(m.scopes))
	for id := range m.scopes {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := m.scopes[target.SessionID(id)]
		w.ws[p.s.ID()] = &watched{s: p.s, top: p.s == s}
	}
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		ws := w.ws[target.SessionID(id)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = w.start(ctx, ws)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			w.stop(ctx)
			w.close()
			return nil, err
		}
	}
	return w, nil
}

func (w *watch) start(ctx context.Context, ws *watched) error {
	ctx, cancel := context.WithTimeout(ctx, w.timeout(ws))
	defer cancel()
	s := ws.s
	ws.shifts = s.ListenBuffered(evShift, eventBuf)
	ws.started = s.ListenBuffered(evAnimStarted, eventBuf)
	ws.update = s.ListenBuffered(evAnimUpdated, eventBuf)
	ws.dropped = s.DroppedEvents()
	enabled.Lock()
	enabled.n[s]++
	enabled.Unlock()
	ws.on = true
	// Enabling replays the shifts the page buffered earlier (filtered out
	// by time below) and lists the running animations (kept: they run
	// while the capture is taken).
	if err := s.Call(ctx, "PerformanceTimeline.enable", map[string]any{"eventTypes": []string{"layout-shift"}}, nil); err != nil {
		return err
	}
	if err := s.Call(ctx, "Animation.enable", nil, nil); err != nil {
		return err
	}
	ws.since = pageClock(ctx, s, w.o.Sensitive.Worlds)
	return nil
}

func (w *watch) timeout(ws *watched) time.Duration {
	if ws.top {
		return w.o.Timeout
	}
	return w.o.Sensitive.FrameTimeout
}

// pageClock returns the page's clock (the one layout shifts are stamped
// with) in epoch seconds, read in our isolated world; without one, the
// local clock.
func pageClock(ctx context.Context, s *cdp.Session, wr *worlds.Registry) float64 {
	if wr != nil {
		var v float64
		if err := wr.CallValue(ctx, s, "", `function(){return (performance.timeOrigin+performance.now())/1000}`, nil, &v); err == nil && v > 0 {
			return v
		}
	}
	return float64(time.Now().UnixNano()) / 1e9
}

// stop turns the reports off (unless another watch still needs them). The
// call is also a round trip after the last measurement, so reports sent
// before it are queued; draining then finds them.
func (w *watch) stop(ctx context.Context) {
	if w == nil || w.stopped {
		return
	}
	w.stopped = true
	var wg sync.WaitGroup
	for _, ws := range w.ws {
		if !ws.on {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.timeout(ws))
			defer cancel()
			enabled.Lock()
			enabled.n[ws.s]--
			last := enabled.n[ws.s] <= 0
			if last {
				delete(enabled.n, ws.s)
			}
			enabled.Unlock()
			if last {
				_ = ws.s.Call(ctx, "PerformanceTimeline.enable", map[string]any{"eventTypes": []string{}}, nil)
				_ = ws.s.Call(ctx, "Animation.disable", nil, nil)
			} else {
				_ = ws.s.Call(ctx, "Page.getLayoutMetrics", nil, nil)
			}
		}()
	}
	wg.Wait()
	runtime.Gosched()
}

// close drops the subscriptions.
func (w *watch) close() {
	if w == nil {
		return
	}
	for _, ws := range w.ws {
		for _, sub := range []*cdp.Subscription{ws.shifts, ws.started, ws.update} {
			if sub != nil {
				sub.Close()
			}
		}
	}
}

// motion is what a watch saw.
type motion struct {
	why     string        // what moved; empty when nothing that matters did
	endless bool          // an animation that never ends moves an area: retrying cannot help
	wait    time.Duration // until the animations that moved an area end
}

// finish stops the watch and judges its reports against the measurements
// taken while it ran.
func (w *watch) finish(ctx context.Context, ms ...*Measurement) motion {
	w.stop(ctx)
	defer w.close()
	sc := scopes{}
	for _, m := range ms {
		sc.merge(m.scopes)
	}
	var mv motion
	for id, p := range sc {
		ws := w.ws[id]
		if ws == nil {
			mv.why = "a frame holding a sensitive field appeared while the screenshot was taken"
			continue
		}
		mv.add(w.judge(ctx, ws, p))
	}
	return mv
}

func (mv *motion) add(o motion) {
	if mv.why == "" {
		mv.why = o.why
	}
	mv.endless = mv.endless || o.endless
	mv.wait = max(mv.wait, o.wait)
}

type shiftEvent struct {
	Event struct {
		Type               string  `json:"type"`
		Time               float64 `json:"time"`
		LayoutShiftDetails *struct {
			Sources []struct {
				NodeID       cdproto.BackendNodeID `json:"nodeId"`
				PreviousRect *domRect              `json:"previousRect"`
				CurrentRect  *domRect              `json:"currentRect"`
			} `json:"sources"`
		} `json:"layoutShiftDetails"`
	} `json:"event"`
}

func empty(r *domRect) bool { return r == nil || r.Width <= 0 || r.Height <= 0 }

type domRect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type animEvent struct {
	Animation struct {
		Name         string  `json:"name"`
		PlayState    string  `json:"playState"`
		PlaybackRate float64 `json:"playbackRate"`
		CurrentTime  float64 `json:"currentTime"`
		Type         string  `json:"type"`
		Source       *struct {
			Delay         float64               `json:"delay"`
			EndDelay      float64               `json:"endDelay"`
			Duration      float64               `json:"duration"`
			Iterations    *float64              `json:"iterations"` // absent: infinite
			BackendNodeID cdproto.BackendNodeID `json:"backendNodeId"`
		} `json:"source"`
	} `json:"animation"`
}

// maxShiftSources is the most sources a layout shift report lists; a full
// list may have left the sensitive node out.
const maxShiftSources = 5

// maxWait bounds how long Capture waits for animations to end before the
// next attempt.
const maxWait = time.Second

func (w *watch) judge(ctx context.Context, ws *watched, p *scope) motion {
	var mv motion
	if ws.s.DroppedEvents() != ws.dropped {
		mv.why = "browser events were lost while the screenshot was taken"
	}
	pad := w.o.MaskPad + 1
	near := func(r *domRect) bool {
		if r == nil {
			return false
		}
		g := Rect{r.X - pad, r.Y - pad, r.Width + 2*pad, r.Height + 2*pad}
		for _, b := range p.boxes {
			if !g.Intersect(b).Empty() {
				return true
			}
		}
		return false
	}
	at := func(r *domRect) bool {
		if r == nil {
			return false
		}
		for _, b := range p.boxes {
			if math.Abs(r.X-b.X) <= pad && math.Abs(r.Y-b.Y) <= pad &&
				math.Abs(r.X+r.Width-b.X-b.W) <= pad && math.Abs(r.Y+r.Height-b.Y-b.H) <= pad {
				return true
			}
		}
		return false
	}
	for raw := range drain(ws.shifts, &mv) {
		var ev shiftEvent
		if json.Unmarshal(raw, &ev) != nil {
			mv.add(motion{why: "a layout shift report could not be read"})
			continue
		}
		d := ev.Event.LayoutShiftDetails
		if d == nil || ev.Event.Time < ws.since {
			continue
		}
		hit := len(d.Sources) >= maxShiftSources
		for _, src := range d.Sources {
			if w.beyond && empty(src.PreviousRect) && at(src.CurrentRect) {
				// Drawn again where it was measured, after a capture beyond
				// the viewport enlarged the page's view for one frame (the
				// browser counts that as a shift of whatever it clipped).
				continue
			}
			if p.related[src.NodeID] || src.NodeID == 0 && (near(src.PreviousRect) || near(src.CurrentRect)) {
				hit = true
			}
		}
		if hit {
			mv.add(motion{why: "the browser drew a sensitive field at another place while the screenshot was taken"})
		}
	}
	// Animations of the area's nodes; those of CSS animations and Web
	// Animations are judged by their keyframes, read in our isolated world.
	type anim struct {
		name    string
		endless bool
		left    time.Duration
	}
	var pending []anim
	for _, sub := range []*cdp.Subscription{ws.started, ws.update} {
		for raw := range drain(sub, &mv) {
			var ev animEvent
			if json.Unmarshal(raw, &ev) != nil {
				mv.add(motion{why: "an animation report could not be read"})
				continue
			}
			a := ev.Animation
			if a.Source == nil || !p.related[a.Source.BackendNodeID] {
				continue
			}
			switch a.PlayState {
			case "paused", "finished", "idle":
				continue
			}
			if a.Type == "CSSTransition" && stillProperty(a.Name) {
				continue
			}
			x := anim{name: a.Name, endless: a.Source.Iterations == nil}
			if !x.endless {
				ms := a.Source.Delay + a.Source.Duration**a.Source.Iterations + a.Source.EndDelay - a.CurrentTime
				if a.PlaybackRate > 0 {
					ms /= a.PlaybackRate
				}
				if ms > 0 && !math.IsInf(ms, 0) && !math.IsNaN(ms) {
					x.left = time.Duration(ms * float64(time.Millisecond))
				}
			}
			if a.Type == "CSSTransition" {
				mv.add(motion{why: "a sensitive field was animated while the screenshot was taken", endless: x.endless, wait: min(x.left, maxWait)})
				continue
			}
			pending = append(pending, x)
		}
	}
	if len(pending) == 0 {
		return mv
	}
	names := make([]string, 0, len(pending))
	seen := map[string]bool{}
	for _, a := range pending {
		if !seen[a.name] {
			seen[a.name] = true
			names = append(names, a.name)
		}
	}
	moving := w.classify(ctx, ws, names)
	for _, a := range pending {
		if m, ok := moving[a.name]; ok && !m {
			continue
		}
		mv.add(motion{why: "a sensitive field was animated while the screenshot was taken", endless: a.endless, wait: min(a.left, maxWait)})
	}
	return mv
}

// drain yields the payloads queued on sub. A subscription the session
// dropped (it lagged, or the session ended) counts as motion: reports may
// be missing.
func drain(sub *cdp.Subscription, mv *motion) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		if sub == nil {
			return
		}
		for {
			select {
			case raw, ok := <-sub.C():
				if !ok {
					mv.add(motion{why: "browser events were lost while the screenshot was taken"})
					return
				}
				if !yield(raw) {
					return
				}
			default:
				return
			}
		}
	}
}

// classify asks our isolated world which of the named animations move
// anything (by their keyframes; a CSS animation not found in the
// document's animations is looked up in its style sheets). Names missing
// from the result could not be judged.
func (w *watch) classify(ctx context.Context, ws *watched, names []string) map[string]bool {
	wr := w.o.Sensitive.Worlds
	if wr == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout(ws))
	defer cancel()
	var out map[string]bool
	if err := wr.CallValue(ctx, ws.s, "", jsClassify, []any{names, stillList}, &out); err != nil {
		return nil
	}
	return out
}

// stillList are the properties whose animation moves nothing: colours,
// opacity and paint that stays inside the element's box or behind it.
var stillList = []string{
	"opacity", "color", "background-color", "background-position", "background-position-x",
	"background-position-y", "background-size", "background-image", "outline-color", "outline-width",
	"outline-offset", "outline-style", "box-shadow", "caret-color", "fill", "stroke", "fill-opacity",
	"stroke-opacity", "stroke-dashoffset", "stop-color", "flood-color", "lighting-color", "visibility",
	"text-decoration-color", "accent-color", "column-rule-color", "border-color",
}

var stillBorder = regexp.MustCompile(`^border(-(top|right|bottom|left|block|inline)(-(start|end))?)?-color$`)

// stillProperty reports whether animating the CSS property p moves nothing.
func stillProperty(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	return stillBorder.MatchString(p) || contains(stillList, p)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// jsClassify runs in our isolated world: for each animation name, true when
// some animation or @keyframes rule of that name (in the document or a
// same-origin frame) animates a property not in still.
const jsClassify = `function(names, still){
const keep=new Set(still), want=new Set(names), meta=new Set(['offset','easing','composite','computedOffset']);
const kebab=k=>k.replace(/[A-Z]/g,c=>'-'+c.toLowerCase());
const stillBorder=/^border(-(top|right|bottom|left|block|inline)(-(start|end))?)?-color$/;
const out={};
const judge=(n,props)=>{let m=false;for(const p of props){if(meta.has(p))continue;const k=kebab(p);if(!keep.has(k)&&!stillBorder.test(k))m=true}out[n]=out[n]===true||m};
const docs=[document];
for(let i=0;i<docs.length&&i<64;i++){const d=docs[i];
 try{for(const f of d.querySelectorAll('iframe,frame')){try{if(f.contentDocument)docs.push(f.contentDocument)}catch(e){}}}catch(e){}
 let as=[];try{as=d.getAnimations()}catch(e){}
 for(const a of as){const n=a.animationName||a.transitionProperty||a.id||'';if(!want.has(n))continue;
  const props=new Set();try{for(const k of a.effect.getKeyframes())for(const p in k)props.add(p)}catch(e){props.add('?')}
  judge(n,props)}
 const sheets=[];try{sheets.push(...d.styleSheets)}catch(e){}try{sheets.push(...(d.adoptedStyleSheets||[]))}catch(e){}
 const walk=(rules,depth)=>{if(!rules||depth>8)return;for(const r of rules){
  if(r.type===7){if(want.has(r.name)){const props=new Set();for(const k of r.cssRules)for(let j=0;j<k.style.length;j++)props.add(k.style[j]);judge(r.name,props)}}
  else if(r.cssRules)walk(r.cssRules,depth+1)}};
 for(const s of sheets){try{walk(s.cssRules,0)}catch(e){}}
}
return out}`

// jitter is a random wait of up to about two frames, so that extra
// measurements do not fall in step with motion driven by a timer.
func jitter(ctx context.Context) error {
	t := time.NewTimer(time.Duration(rand.Int64N(int64(33 * time.Millisecond))))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
