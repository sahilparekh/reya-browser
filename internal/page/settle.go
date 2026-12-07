package page

import (
	"context"
	"sync"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Settle timings.
const (
	navWindow      = 150 * time.Millisecond // how long a navigation may take to start after input
	lateNavWindow  = 2 * time.Second        // with settle=navigation
	quickWindow    = 50 * time.Millisecond  // after a failed action
	domReadyCap    = 10 * time.Second       // waiting for DOMContentLoaded after a navigation
	quietMS        = 100                    // DOM quiet period
	inPageCap      = 1500 * time.Millisecond
	afterNavCap    = 3 * time.Second
	batchCap       = 800 * time.Millisecond
	quickCap       = 300 * time.Millisecond
	netQuiet       = 250 * time.Millisecond
	pollEvery      = 50 * time.Millisecond
	navigationName = "DOMContentLoaded"
)

// watcher follows what the page does while an action runs: navigations of
// the main frame, same-document URL changes, dialogs and tabs it opens.
type watcher struct {
	p       *Page
	remove  []func()
	changed chan struct{}

	mu sync.Mutex
	st watchState
}

// watchState is what a watcher has seen so far.
type watchState struct {
	requested bool   // a navigation was requested or started
	committed bool   // the main frame committed a new document
	ready     bool   // DOMContentLoaded of the new document
	stopped   bool   // the main frame stopped loading
	sameDoc   bool   // URL changed within the document
	loader    string // loader of the committed document
	toURL     string
	dialog    bool
	dialogMsg string
	opened    []target.Info
}

func (p *Page) watch() *watcher {
	w := &watcher{p: p, changed: make(chan struct{}, 1)}
	main := string(p.t.ID())
	on := func(method string, fn func(raw jsonv2.Value)) {
		w.remove = append(w.remove, p.s.OnEvent(method, func(ev cdp.Event) {
			w.mu.Lock()
			fn(ev.Params)
			w.mu.Unlock()
			w.signal()
		}))
	}
	on(page.FrameRequestedNavigation.Method, func(raw jsonv2.Value) {
		var e page.EventFrameRequestedNavigation
		if unmarshal(raw, &e) == nil && string(e.FrameID) == main {
			w.st.requested = true
			w.st.toURL = e.URL
		}
	})
	on(page.FrameStartedLoading.Method, func(raw jsonv2.Value) {
		var e page.EventFrameStartedLoading
		if unmarshal(raw, &e) == nil && string(e.FrameID) == main {
			w.st.requested = true
		}
	})
	on(page.FrameStoppedLoading.Method, func(raw jsonv2.Value) {
		var e page.EventFrameStoppedLoading
		if unmarshal(raw, &e) == nil && string(e.FrameID) == main {
			w.st.stopped = true
		}
	})
	on(page.FrameNavigated.Method, func(raw jsonv2.Value) {
		var e page.EventFrameNavigated
		if unmarshal(raw, &e) == nil && e.Frame != nil && e.Frame.ParentID == "" {
			w.st.requested, w.st.committed = true, true
			w.st.loader = string(e.Frame.LoaderID)
			w.st.toURL = e.Frame.URL + e.Frame.URLFragment
			if e.Type == page.NavigationTypeBackForwardCacheRestore {
				w.st.ready = true
			}
		}
	})
	on(page.NavigatedWithinDocument.Method, func(raw jsonv2.Value) {
		var e page.EventNavigatedWithinDocument
		if unmarshal(raw, &e) == nil && string(e.FrameID) == main {
			w.st.sameDoc = true
			w.st.toURL = e.URL
		}
	})
	on(page.LifecycleEvent.Method, func(raw jsonv2.Value) {
		var e page.EventLifecycleEvent
		if unmarshal(raw, &e) == nil && string(e.FrameID) == main && e.Name == navigationName &&
			(w.st.loader == "" || string(e.LoaderID) == w.st.loader) && w.st.committed {
			w.st.ready = true
		}
	})
	on(page.DomContentEventFired.Method, func(jsonv2.Value) {
		if w.st.committed {
			w.st.ready = true
		}
	})
	on(page.JavascriptDialogOpening.Method, func(raw jsonv2.Value) {
		var e page.EventJavascriptDialogOpening
		if unmarshal(raw, &e) == nil {
			w.st.dialog = true
			w.st.dialogMsg = e.Message
		}
	})
	b := p.s.Conn().Browser()
	w.remove = append(w.remove, b.OnEvent(target.TargetCreated.Method, func(ev cdp.Event) {
		var e target.EventTargetCreated
		if unmarshal(ev.Params, &e) == nil && e.TargetInfo != nil && e.TargetInfo.OpenerID == p.t.ID() &&
			e.TargetInfo.Type == "page" {
			w.mu.Lock()
			w.st.opened = append(w.st.opened, *e.TargetInfo)
			w.mu.Unlock()
			w.signal()
		}
	}))
	return w
}

func (w *watcher) signal() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *watcher) close() {
	for _, r := range w.remove {
		r()
	}
	w.remove = nil
}

func (w *watcher) snapshot() watchState {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.st
	st.opened = append([]target.Info(nil), w.st.opened...)
	return st
}

// until waits for cond (checked on every page event) or the deadline.
func (w *watcher) until(ctx context.Context, deadline time.Time, cond func(s watchState) bool) bool {
	for {
		if cond(w.snapshot()) {
			return true
		}
		d := time.Until(deadline)
		if d <= 0 {
			return false
		}
		t := time.NewTimer(d)
		select {
		case <-w.changed:
			t.Stop()
		case <-t.C:
			return cond(w.snapshot())
		case <-ctx.Done():
			t.Stop()
			return false
		}
	}
}

// notices adds what the watcher saw to a result. started is the address the tab showed when
// the action began.
func (w *watcher) notices(r *action.Result, p *Page, started string) {
	s := w.snapshot()
	for _, o := range s.opened {
		r.Changed = true
		// The address a window opens with is written by the page that opened it, which the
		// tab may have left since (maskStarted).
		u := p.maskStarted(started, o.URL)
		r.AddNotice("tab.opened", "the action opened a new tab: "+u, map[string]any{"target_id": string(o.TargetID), "url": u})
	}
	if s.dialog {
		r.AddNotice("dialog.opened", "a JavaScript dialog is open: "+p.clip(s.dialogMsg, 120), nil)
	}
}

// settle waits for the page to come to rest after an action: a navigation
// that starts within a short window is followed to DOMContentLoaded, then
// the DOM must be quiet (and the network idle, with a tracker), within caps.
func (p *Page) settle(ctx context.Context, w *watcher, mode string) *action.Settle {
	start := time.Now()
	if mode == "none" {
		return &action.Settle{Why: "none"}
	}
	window, capIn := navWindow, inPageCap
	switch mode {
	case "navigation":
		window = lateNavWindow
	case "quick":
		window, capIn = quickWindow, quickCap
	}
	if b, ok := inBatch(ctx); ok && !b.final {
		capIn = batchCap
	}
	w.until(ctx, start.Add(window), func(s watchState) bool { return s.requested || s.sameDoc || s.dialog || len(s.opened) > 0 })
	s := w.snapshot()
	why := "quiet"
	limit := capIn
	if s.dialog {
		return &action.Settle{MS: time.Since(start).Milliseconds(), Why: "dialog"}
	}
	if s.requested && !s.sameDoc {
		why = "navigation"
		limit = afterNavCap
		readyBy := time.Now().Add(domReadyCap)
		nl, limited := ctx.Value(navLimitKey{}).(*navLimit)
		if limited && nl.deadline.Before(readyBy) {
			readyBy = nl.deadline
		}
		ok := w.until(ctx, readyBy, func(s watchState) bool {
			return (s.committed && s.ready) || s.dialog || (s.stopped && !s.committed)
		})
		s = w.snapshot()
		if s.dialog {
			return &action.Settle{MS: time.Since(start).Milliseconds(), Why: "dialog"}
		}
		if !ok {
			if limited && !time.Now().Before(nl.deadline) {
				nl.expired = true
			}
			return &action.Settle{MS: time.Since(start).Milliseconds(), Why: "still_loading"}
		}
		if !s.committed {
			why = "quiet" // the navigation did not happen (download, cancelled)
		}
	}
	deadline := time.Now().Add(limit)
	if p.quiet(ctx, deadline) == "cap" {
		why = "cap"
	}
	if p.o.Network != nil && !p.networkIdle(ctx, deadline, netQuiet) {
		why = "cap"
	}
	return &action.Settle{MS: time.Since(start).Milliseconds(), Why: why}
}

// quiet waits until the main document has had no mutation for quietMS;
// it returns "quiet" or "cap".
func (p *Page) quiet(ctx context.Context, deadline time.Time) string {
	if p.quietFor(ctx, deadline, quietMS) {
		return "quiet"
	}
	return "cap"
}

// navLimit bounds a whole navigation, load wait included; settle marks it
// expired when the document was not ready in time.
type navLimit struct {
	deadline time.Time
	timeout  time.Duration
	url      string
	expired  bool
}

type navLimitKey struct{}

// quietFor waits until the main document has had no mutation for quiet
// ms, before deadline. Every script call is bounded by the deadline too: a
// JavaScript dialog makes them block.
func (p *Page) quietFor(ctx context.Context, deadline time.Time, quiet int) bool {
	if time.Until(deadline) <= 0 {
		return false
	}
	if open, _ := p.dialogOpen(); open {
		return false
	}
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(250*time.Millisecond))
	defer cancel()
	rec, err := p.o.Worlds.Call(ctx, p.s, "", jsQuietStart, nil, worlds.CallOptions{ObjectGroup: p.group})
	if err != nil || rec == nil || rec.ObjectID == "" {
		return false
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, _ = p.callOnRaw(sctx, p.s, rec.ObjectID, jsQuietStop, nil, true)
	}()
	want := time.Duration(quiet) * time.Millisecond
	for {
		var since float64
		if err := p.callOn(ctx, p.s, rec.ObjectID, jsQuietPoll, nil, &since); err != nil {
			return false // the document went away
		}
		left := want - time.Duration(since)*time.Millisecond
		if left <= 0 {
			return true
		}
		if time.Now().Add(left).After(deadline) {
			if !sleep(ctx, time.Until(deadline)) {
				return false
			}
			if err := p.callOn(ctx, p.s, rec.ObjectID, jsQuietPoll, nil, &since); err != nil {
				return false
			}
			return time.Duration(since)*time.Millisecond >= want
		}
		if !sleep(ctx, max(left, 10*time.Millisecond)) {
			return false
		}
	}
}

// networkIdle waits until the tracker reports nothing in flight for quiet.
func (p *Page) networkIdle(ctx context.Context, deadline time.Time, quiet time.Duration) bool {
	var since time.Time
	for {
		if p.o.Network.Inflight(p.t.ID()) == 0 {
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= quiet {
				return true
			}
		} else {
			since = time.Time{}
		}
		if time.Now().After(deadline) {
			return false
		}
		if !sleep(ctx, pollEvery) {
			return false
		}
	}
}

// sleep waits d or until ctx ends; it reports whether d elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func marshal(v any) ([]byte, error) { return jsonv2.Marshal(v) }

func unmarshal(raw []byte, out any) error {
	return jsonv2.Unmarshal(raw, out, jsonv2.AllowInvalidUTF8(true))
}

// clip shortens page text for a message. The output masker runs first, on the whole text: a
// value cut in two could no longer be recognised, and its start would be shown.
func (p *Page) clip(s string, n int) string {
	if m := p.o.Mask; m != nil {
		s = m(s)
	}
	return clip(s, n)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
