package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// observeTypes are the targets whose traffic and log are captured.
var observeTypes = []string{"page", "iframe", "worker", "service_worker", "shared_worker"}

// observeHook attaches network capture, request interception and console capture to every
// target before it runs. The three attaches are independent and start together, so their first
// calls reach the browser in one burst: on a tab opened without access to its opener the browser
// runs the tab as soon as the hook has sent its calls, and only that first burst is sure to land
// before the page's first request.
func observeHook(rt *Session, m *targets.Manager, tr *tabs.Tracker) targets.Hook {
	return targets.Hook{
		Name:     "observe",
		Priority: targets.PriorityNetwork,
		Types:    observeTypes,
		Run: func(ctx context.Context, t *targets.Target) error {
			s := t.Session()
			tab := tabOf(m, tr, t.Info(), 0)
			typ := t.Type()
			// What the target sends and logs is judged by the place it runs at the moment
			// (strike.go): the address of its document, kept from its own navigations.
			lt := rt.trackLive(m, tr, t, tab)
			where := func() []string { return rt.placesNow(m, tr, lt) }
			var wg sync.WaitGroup
			errs := make([]error, 3)
			run := func(i int, fn func() error) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = fn()
				}()
			}
			run(0, func() error { return rt.Recorder.AttachFrom(ctx, s, tab, where) })
			if typ == "page" || typ == "iframe" {
				run(1, func() error { return rt.Router.Attach(ctx, s, tab) })
			}
			run(2, func() error { return rt.Console.AttachFrom(ctx, s, tab, where) })
			wg.Wait()
			return errors.Join(errs...)
		},
	}
}

// tabOf returns the tab a target's traffic belongs to: a page's own tab, the tab of the page an
// iframe or dedicated worker belongs to, or "sw" for service and shared workers.
func tabOf(m *targets.Manager, tr *tabs.Tracker, info targets.Info, depth int) string {
	switch info.Type {
	case "page":
		return tr.TabOf(info.TargetID)
	case "service_worker", "shared_worker":
		return "sw"
	}
	if depth > 16 || info.ParentSession == "" {
		return ""
	}
	parent := m.BySession(info.ParentSession)
	if parent == nil {
		return ""
	}
	return tabOf(m, tr, parent.Info(), depth+1)
}

// liveTarget is the place a target runs: the address of its document, kept from the
// navigations its own session tells (in the order of everything else that session tells, so a
// request is judged by the document that was there when it was sent).
type liveTarget struct {
	id     target.ID
	typ    string
	tab    string
	url    atomic.Pointer[string]
	wasWeb atomic.Bool // it has shown a document with an address of its own
	// born is the place a page that was opened by another page had when it was opened: its
	// opener's. A page writes the empty document of a window it opens, and chooses the address
	// the window loads first.
	born   string
	opened bool
	// parent is the target a frame or a worker belongs to.
	parent target.SessionID
	// doc is, for a page, the count its document counts from (stale.go).
	doc *docTime
}

func (lt *liveTarget) now() string {
	if u := lt.url.Load(); u != nil {
		return *u
	}
	return ""
}

func (lt *liveTarget) set(u string) {
	lt.url.Store(&u)
	if placeOrigin(u) != "" {
		lt.wasWeb.Store(true)
	}
}

// trackLive starts keeping the place of a target, before the target runs.
func (rt *Session) trackLive(m *targets.Manager, tr *tabs.Tracker, t *targets.Target, tab string) *liveTarget {
	info := t.Info()
	lt := &liveTarget{id: t.ID(), typ: t.Type(), tab: tab, parent: info.ParentSession}
	if lt.typ == "page" {
		lt.doc = rt.firstDoc(info.OpenerID, info.URL)
	}
	if lt.typ == "page" && info.OpenerID != "" {
		// A window another page opened. The address the browser tells for it before it has
		// loaded anything is the one its opener asked for, so it is not taken as the window's
		// own: until its first document is there, the window is its opener's.
		lt.opened = true
		lt.born = unknownPlace
		op, known := rt.live.Load(info.OpenerID)
		if known {
			lt.born = rt.placeNow(m, tr, op.(*liveTarget))
		}
		// With a reference kept between the two windows, either can send the other anywhere
		// from now on (steer.go).
		if info.CanAccessOpener {
			if known && op.(*liveTarget).tab != "" {
				rt.steer.link(tab, op.(*liveTarget).tab)
			} else {
				rt.steer.unknown(tab)
			}
		}
	} else {
		lt.set(info.URL)
		rt.steer.show(tab, string(lt.id), placeOrigin(info.URL))
	}
	rt.live.Store(lt.id, lt)
	if lt.typ == "page" && tab != "" {
		rt.tabLive.Store(tab, lt)
	}
	s := t.Session()
	var removes []func()
	if lt.typ == "page" || lt.typ == "iframe" {
		removes = append(removes, s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
			var p struct {
				Frame struct {
					ID          string `json:"id"`
					URL         string `json:"url"`
					LoaderID    string `json:"loaderId"`
					Unreachable string `json:"unreachableUrl"`
				} `json:"frame"`
			}
			if json.Unmarshal(ev.Params, &p) == nil && p.Frame.ID == string(lt.id) {
				lt.set(p.Frame.URL)
				rt.steer.show(tab, string(lt.id), placeOrigin(p.Frame.URL))
				// The page has a new document: it counts from now, or from where its
				// history entry does (stale.go).
				rt.docCommitted(lt, s, p.Frame.URL, p.Frame.Unreachable, p.Frame.LoaderID)
			}
		}))
	}
	if lt.doc != nil {
		removes = append(removes, s.OnEvent(page.NavigatedWithinDocument.Method, func(ev cdp.Event) {
			var p struct {
				FrameID string `json:"frameId"`
			}
			if json.Unmarshal(ev.Params, &p) == nil && p.FrameID == string(lt.id) {
				rt.docMoved(lt, s)
			}
		}))
	}
	go func() {
		<-s.Done()
		for _, remove := range removes {
			remove()
		}
		rt.live.CompareAndDelete(lt.id, lt)
		rt.steer.gone(tab, string(lt.id))
		if lt.typ == "page" && tab != "" {
			rt.tabLive.CompareAndDelete(tab, lt)
			rt.places.Delete(tab)
			rt.ranScript.Delete(tab)
		}
	}()
	return lt
}

// placeNow returns the place a target runs at the moment: the address of its document, or,
// for a document with no address of its own (an empty or inline one), the place of whoever
// wrote it: the target a frame or a worker belongs to, the page that opened a window. The
// empty page of a tab the agent opened, which nothing has run script in, is the agent's own
// doing (agentPlace). Anything else is not known (unknownPlace).
func (rt *Session) placeNow(m *targets.Manager, tr *tabs.Tracker, lt *liveTarget) string {
	for range 16 {
		u := lt.now()
		if placeOrigin(u) != "" {
			return u
		}
		if lt.typ == "page" {
			switch {
			case lt.wasWeb.Load():
				// It left a page for a document without an address: whose that is cannot
				// be told from here.
				return unknownPlace
			case lt.opened:
				return lt.born
			case blankAddress(u) && lt.tab != "" && tr != nil && !rt.tabScripted(lt.tab) && tabOpenedByAgent(tr, lt.tab):
				return agentPlace
			}
			return unknownPlace
		}
		if lt.parent == "" || m == nil {
			return unknownPlace
		}
		pt := m.BySession(lt.parent)
		if pt == nil {
			return unknownPlace
		}
		v, ok := rt.live.Load(pt.ID())
		if !ok {
			return unknownPlace
		}
		lt = v.(*liveTarget)
	}
	return unknownPlace
}

// placesNow returns the places what a target does comes from at the moment: the place it
// runs (placeNow) and, for a frame or a worker, the places of the targets that hold it, as
// places above its own (abovePlace): a document can send the frames inside it anywhere.
func (rt *Session) placesNow(m *targets.Manager, tr *tabs.Tracker, lt *liveTarget) []string {
	out := []string{rt.placeNow(m, tr, lt)}
	add := func(p string) {
		if p == agentPlace || p == pagePlace || strings.TrimSpace(p) == "" {
			p = unknownPlace
		}
		if p = abovePlace + p; !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for range 16 {
		if lt.typ == "page" || lt.parent == "" {
			return out
		}
		var up *liveTarget
		if m != nil {
			if pt := m.BySession(lt.parent); pt != nil {
				if v, ok := rt.live.Load(pt.ID()); ok {
					up = v.(*liveTarget)
				}
			}
		}
		if up == nil {
			add(unknownPlace)
			return out
		}
		add(rt.placeNow(m, tr, up))
		lt = up
	}
	add(unknownPlace)
	return out
}

// blankAddress reports the address of an empty document.
func blankAddress(u string) bool {
	u = strings.ToLower(strings.TrimSpace(u))
	return u == "" || u == "about:blank"
}

// tabOpenedByAgent reports whether the tab layer opened tab itself, for the agent.
func tabOpenedByAgent(tr *tabs.Tracker, tab string) bool {
	for _, t := range tr.List().Tabs {
		if t.ID == tab {
			return t.Origin == tabs.OriginAgent && t.Opener == nil
		}
	}
	return false
}

// pageNow returns the address the page of tab shows, as its session last told ("" when not
// known). It takes no lock and asks nothing.
func (rt *Session) pageNow(tab string) string {
	if v, ok := rt.tabLive.Load(tab); ok {
		return v.(*liveTarget).now()
	}
	return ""
}

// tabScripted reports whether the agent ran script in tab.
func (rt *Session) tabScripted(tab string) bool {
	_, ok := rt.ranScript.Load(tab)
	return ok
}
