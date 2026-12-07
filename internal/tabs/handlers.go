package tabs

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fedcm"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// watch installs the event handlers on a page or frame session and
// registers a page as a tab. It runs as the target attaches, before any of
// its events are delivered, and makes no call.
func (t *Tracker) watch(tg *targets.Target) {
	isPage := tg.Type() == "page"
	rms := t.watchTarget(tg, isPage)
	if !lockedGet(t, func() bool { return t.watchLocked(tg, isPage, rms) }) {
		for _, rm := range rms {
			rm()
		}
		return
	}
	if isPage {
		t.register(tg)
	}
	// If the init pipeline gives up before setup ran (the shared deadline
	// passed), set the target up once it runs.
	t.spawn(func() {
		select {
		case <-tg.Ready():
		case <-t.ctx.Done():
			return
		}
		done := lockedGet(t, func() bool { return t.setUp[tg.ID()] })
		if done || tg.Session().Err() != nil {
			return
		}
		ctx, cancel := t.callCtx()
		defer cancel()
		if err := t.setup(ctx, tg); err != nil && tg.Session().Err() == nil && t.ctx.Err() == nil {
			t.log.Warn("tabs: late setup of a target failed", "target", tg.ID(), "err", err)
		}
	})
}

// watchLocked records tg's handler removers and frame; it reports false
// when tg is already watched or the tracker closed.
func (t *Tracker) watchLocked(tg *targets.Target, isPage bool, rms []func()) bool {
	if t.closed || t.watched[tg.ID()] {
		return false
	}
	t.watched[tg.ID()] = true
	t.removers[tg.ID()] = append(t.removers[tg.ID()], rms...)
	info := tg.Info()
	if !isPage && info.ParentSession != "" {
		// A cross-site frame belongs to the tab of the session it was
		// attached through.
		if pt := t.m.BySession(info.ParentSession); pt != nil {
			t.frameParent[cdproto.FrameID(tg.ID())] = pt.ID()
		}
	}
	t.frameLocked(cdproto.FrameID(tg.ID()), info.ParentFrameID, info.URL, tg.ID())
	return true
}

// frameLocked records what is known of a frame.
func (t *Tracker) frameLocked(id, parent cdproto.FrameID, url string, owner target.ID) {
	if id == "" {
		return
	}
	n := t.frames[id]
	if n == nil {
		if len(t.frames) > 8192 {
			return // a page making frames without end
		}
		n = &frameNode{owner: owner}
		t.frames[id] = n
	}
	if parent != "" {
		n.parent = parent
	}
	if url != "" {
		n.url = url
	}
}

// frameChainLocked returns the origins of frame and of every frame above
// it, innermost first; url is frame's own URL.
func (t *Tracker) frameChainLocked(frame cdproto.FrameID, url, tab string) []string {
	out := []string{originOf(url)}
	seen := map[cdproto.FrameID]bool{frame: true}
	top := false
	cur := frame
	if n := t.frames[cur]; n == nil || n.parent == "" {
		top = t.byTarget[target.ID(cur)] != nil
	}
	for range 64 {
		n := t.frames[cur]
		if n == nil || n.parent == "" || seen[n.parent] {
			break
		}
		cur = n.parent
		seen[cur] = true
		p := t.frames[cur]
		u := ""
		if p != nil {
			u = p.url
		}
		if r := t.byTarget[target.ID(cur)]; r != nil {
			u = t.urlLocked(r)
			top = true
		}
		out = append(out, originOf(u))
	}
	if !top {
		// The chain is incomplete: the tab's own page is always above.
		if r := t.tabs[tab]; r != nil {
			out = append(out, originOf(t.urlLocked(r)))
		}
	}
	return out
}

// originOf returns the origin of a URL ("null" when it has none).
func originOf(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return "null"
	}
	return strings.ToLower(p.Scheme) + "://" + strings.ToLower(p.Host)
}

// setup is the tracker's init hook for page and frame targets: it turns on
// file-chooser interception, and FedCM on pages. It runs while the target
// is still paused. The calls are sent together: on a tab whose replies the
// browser holds until it runs, only the first burst of a hook's calls is
// sure to arrive before the page does.
func (t *Tracker) setup(ctx context.Context, tg *targets.Target) error {
	isPage := tg.Type() == "page"
	s := tg.Session()
	calls := []func() error{
		func() error {
			_, err := cdproto.Call(ctx, s, page.SetInterceptFileChooserDialog, page.SetInterceptFileChooserDialogParams{Enabled: true})
			return err
		},
	}
	if isPage && !t.o.FedCM.Disabled {
		calls = append(calls, func() error {
			p := fedcm.EnableParams{}
			if t.o.FedCM.NoRejectionDelay {
				yes := true
				p.DisableRejectionDelay = &yes
			}
			if _, err := cdproto.Call(ctx, s, fedcm.Enable, p); err != nil {
				return err
			}
			if t.o.FedCM.ResetCooldown {
				var err error
				t.resetOnce.Do(func() { _, err = cdproto.Call(ctx, s, fedcm.ResetCooldown, cdproto.Empty{}) })
				return err
			}
			return nil
		})
	}
	// Sent together; the replies are awaited together.
	errs := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer t.recoverPanic("preparing a tab")
			errs[i] = c()
		}()
	}
	wg.Wait()
	err := errors.Join(errs...)
	if err == nil {
		t.locked(func() { t.setUp[tg.ID()] = true })
	}
	return err
}

// watchTarget installs the handlers on a page or frame session.
func (t *Tracker) watchTarget(tg *targets.Target, isPage bool) []func() {
	s := tg.Session()
	id := tg.ID()
	main := cdproto.FrameID(id)
	on := func(method string, fn func(cdp.Event)) func() { return s.OnEvent(method, t.safe(method, fn)) }
	rms := []func(){
		on(page.FrameAttached.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameAttached](ev.Params); ok && p.FrameID != "" {
				t.locked(func() {
					t.frameParent[p.FrameID] = id
					t.frameLocked(p.FrameID, p.ParentFrameID, "", id)
					t.notifyLocked()
				})
			}
		}),
		on(page.FrameDetached.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameDetached](ev.Params); ok && p.Reason == page.FrameDetachedReasonRemove {
				t.locked(func() {
					if t.frameParent[p.FrameID] == id {
						delete(t.frameParent, p.FrameID)
					}
					if n := t.frames[p.FrameID]; n != nil && n.owner == id {
						delete(t.frames, p.FrameID)
					}
				})
			}
		}),
		on(page.WindowOpen.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventWindowOpen](ev.Params); ok {
				t.onWindowOpen(main, p)
			}
		}),
		on(page.JavascriptDialogOpening.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventJavascriptDialogOpening](ev.Params); ok {
				t.onDialogOpening(s, main, p)
			}
		}),
		on(page.JavascriptDialogClosed.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventJavascriptDialogClosed](ev.Params); ok {
				t.onDialogClosed(s, p)
			}
		}),
		on(page.FileChooserOpened.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFileChooserOpened](ev.Params); ok {
				t.onFileChooser(s, main, p)
			}
		}),
	}
	rms = append(rms, on(page.FrameNavigated.Method, func(ev cdp.Event) {
		if p, ok := decode[page.EventFrameNavigated](ev.Params); ok && p.Frame != nil {
			u := p.Frame.URL + p.Frame.URLFragment
			var tab string
			t.locked(func() {
				t.faultPoint("frameNavigated")
				t.frameLocked(p.Frame.ID, p.Frame.ParentID, u, id)
				tab = t.ownerTabLocked(p.Frame.ID)
				if isPage && t.byTarget[id] == nil && t.prerender[id] != nil && tab != "" && t.preOwner[id] == "" {
					// A page prerendered for a tab: if it is activated, it becomes a tab of its
					// own that carries on from this one.
					t.preOwner[id] = tab
				}
				t.notifyLocked()
			})
			if f := t.o.OnFrame; f != nil {
				f(tab, u)
			}
		}
	}))
	if !isPage {
		return rms
	}
	update := func(fn func(r *tabRec)) {
		t.locked(func() {
			if r := t.byTarget[id]; r != nil {
				fn(r)
				t.notifyLocked()
			}
		})
	}
	return append(rms,
		on(page.FrameStartedLoading.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameStartedLoading](ev.Params); ok && p.FrameID == main {
				update(func(r *tabRec) { r.loading = true; r.navSeq++ })
			}
		}),
		on(page.FrameStoppedLoading.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameStoppedLoading](ev.Params); ok && p.FrameID == main {
				update(func(r *tabRec) { r.loading = false })
				t.titleSoon(id)
			}
		}),
		on(page.DomContentEventFired.Method, func(cdp.Event) { t.titleSoon(id) }),
		on(page.FrameNavigated.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameNavigated](ev.Params); ok && p.Frame != nil && p.Frame.ParentID == "" {
				u := p.Frame.URL + p.Frame.URLFragment
				var dirs []string
				update(func(r *tabRec) {
					r.url = u
					r.docs++
					r.committed(u)
					// The page that was given upload copies is gone.
					dirs = t.dropSnapshotsLocked(r.id)
				})
				if len(dirs) > 0 {
					removeAll(dirs)
					t.locked(t.notifyLocked)
				}
			}
		}),
		on(page.NavigatedWithinDocument.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventNavigatedWithinDocument](ev.Params); ok && p.FrameID == main {
				update(func(r *tabRec) { r.url = p.URL })
				t.titleSoon(id)
			}
		}),
		on(fedcm.DialogShown.Method, func(ev cdp.Event) {
			if p, ok := decode[fedcm.EventDialogShown](ev.Params); ok {
				t.onFedCMShown(s, id, p)
			}
		}),
		on(fedcm.DialogClosed.Method, func(ev cdp.Event) {
			if p, ok := decode[fedcm.EventDialogClosed](ev.Params); ok {
				t.onFedCMClosed(p.DialogID)
			}
		}),
	)
}

// watchBrowser installs the handlers on the browser session.
func (t *Tracker) watchBrowser(b *cdp.Session) []func() {
	on := func(method string, fn func(cdp.Event)) func() { return b.OnEvent(method, t.safe(method, fn)) }
	return []func(){
		on(target.TargetInfoChanged.Method, func(ev cdp.Event) {
			if p, ok := decode[target.EventTargetInfoChanged](ev.Params); ok && p.TargetInfo != nil {
				t.onInfoChanged(p.TargetInfo)
			}
		}),
		on(target.TargetDestroyed.Method, func(ev cdp.Event) {
			if p, ok := decode[target.EventTargetDestroyed](ev.Params); ok {
				t.onDestroyed(p.TargetID, "page")
			}
		}),
		on(target.TargetCrashed.Method, func(ev cdp.Event) {
			if p, ok := decode[target.EventTargetCrashed](ev.Params); ok {
				t.onCrashed(p)
			}
		}),
		on(browser.DownloadWillBegin.Method, func(ev cdp.Event) { t.onDownloadWillBegin(ev.Params) }),
		on(browser.DownloadProgress.Method, func(ev cdp.Event) { t.onDownloadProgress(ev.Params) }),
	}
}

// titleSoon reads the title of the tab of page target id from the worker.
func (t *Tracker) titleSoon(id target.ID) {
	r := lockedGet(t, func() *tabRec { return t.byTarget[id] })
	if r == nil {
		return
	}
	t.do(func() {
		ctx, cancel := t.callCtx()
		defer cancel()
		t.refreshTitle(ctx, r)
	})
}

func (t *Tracker) onInfoChanged(info *target.Info) {
	tg := lockedGet(t, func() *targets.Target {
		if r := t.byTarget[info.TargetID]; r != nil {
			r.title, r.titleAt, r.titleDoc = info.Title, info.URL, r.docs
			if r.url == "" || r.url == "about:blank" {
				r.url = info.URL
			}
			// The browser's own record of the address: it keeps a text directive a page's
			// script cannot see, and tells of it even when the frame's event was missed.
			if !r.directiveDoc && targets.HasTextDirective(info.URL) {
				r.committed(info.URL)
			}
			t.notifyLocked()
			return nil
		}
		return t.prerender[info.TargetID]
	})
	if tg != nil && info.Type == "page" && info.Subtype == "" {
		// A prerendered page was activated: it is a tab now.
		t.spawn(func() {
			// The manager's registry may still hold the old subtype.
			ctx, cancel := t.callCtx()
			defer cancel()
			_, _ = t.m.WaitFor(ctx, func(i targets.Info) bool { return i.TargetID == info.TargetID && i.Subtype == "" })
			t.register(tg)
		})
	}
}

func (t *Tracker) onCrashed(p target.EventTargetCrashed) {
	r := lockedGet(t, func() *tabRec { return t.byTarget[p.TargetID] })
	if r == nil {
		return
	}
	t.emit(Notice{Type: EventTabCrashed, Tab: r.id,
		Text: r.id + " crashed — open a URL in it to load it again, or tabs(action=close)",
		Data: map[string]any{"tab": r.id, "status": p.Status, "error_code": p.ErrorCode}})
}

// onWindowOpen records a window.open and pairs it with the tab it opened,
// or reports it as blocked when no tab follows. The tab may have attached
// first (the two arrive on different sessions): then it is matched now,
// and its opener corrected if it was only guessed.
func (t *Tracker) onWindowOpen(frame cdproto.FrameID, p page.EventWindowOpen) {
	t.mu.Lock()
	defer t.mu.Unlock()
	owner := t.ownerTabLocked(frame)
	if owner == "" || t.closed {
		return
	}
	wo := &windowOpen{tab: owner, url: p.URL, features: p.WindowFeatures, gesture: p.UserGesture, at: time.Now()}
	t.openEpoch++
	var best *tabRec
	for _, r := range t.tabs {
		if r.matched || r.origin == OriginAgent || r.id == owner || wo.at.Sub(r.created) > t.o.BlockedAfter {
			continue
		}
		mine := r.opener == owner
		guessed := (r.opener == "" || r.heuristic) && r.origin != OriginFedCM && sameURL(p.URL, r.url)
		if (mine || guessed) && (best == nil || r.created.Before(best.created)) {
			best = r
		}
	}
	if best != nil {
		if best.opener != owner {
			// The opener was guessed from timing, or unknown: this
			// window.open tells.
			if best.held {
				// Not announced yet: follow by the real opener. A tab already
				// announced stays where its notice said.
				t.unfollowLocked(best)
				best.opener, best.origin = owner, OriginPage
				t.followLocked(best)
			} else {
				best.opener, best.origin = owner, OriginPage
			}
		}
		best.heuristic = false
		t.matchOpenLocked(best, wo)
	} else {
		t.opens = append(t.opens, wo)
		t.after(t.o.BlockedAfter, "checking a window.open", func() { t.checkBlocked(wo) })
	}
	t.notifyLocked()
}

func (t *Tracker) checkBlocked(wo *windowOpen) {
	blocked := lockedGet(t, func() bool {
		if t.closed {
			return false
		}
		t.opens = deleteFirst(t.opens, wo)
		return !wo.matched && t.liveLocked(wo.tab) != nil
	})
	if blocked {
		st := t.o.Known.Now() // read before the address is judged
		t.emit(Notice{Type: EventPopupBlocked, Tab: wo.tab, Text: textPopupBlocked(wo.tab, t.o.MaskTab(wo.tab, wo.url), wo.gesture),
			Data: map[string]any{"tab": wo.tab, "url": wo.url, "user_gesture": wo.gesture}, stamp: st})
	}
}

func deleteFirst[T comparable](s []T, v T) []T {
	for i, x := range s {
		if x == v {
			return append(s[:i:i], s[i+1:]...)
		}
	}
	return s
}
