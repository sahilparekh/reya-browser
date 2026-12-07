package tabs

import (
	"context"
	"fmt"
	"slices"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// TabInfo is one tab, as the agent sees it.
type TabInfo struct {
	ID     string  `json:"id"`
	Kind   string  `json:"kind"`
	Opener *string `json:"opener"`
	URL    string  `json:"url"`
	Title  string  `json:"title"`
	Origin string  `json:"origin"`
	Active bool    `json:"active"`
	// Dialog is the id of a dialog that waits on this tab, if any.
	Dialog string `json:"dialog,omitempty"`
	// TargetID is the browser's id for the tab (not shown to agents).
	TargetID target.ID `json:"-"`
	// TitleAt is the address the browser told Title with (not shown to agents): the title
	// is judged by it. It is not always URL: the two are told by different parts of the
	// browser, and for a moment after a page arrives one can be ahead of the other.
	TitleAt string `json:"-"`
}

// TabsResult is the answer to a `tabs` call.
type TabsResult struct {
	Active string    `json:"active"`
	Follow string    `json:"follow"`
	Tabs   []TabInfo `json:"tabs"`
}

// TabsRequest is a `tabs` tool call.
type TabsRequest struct {
	// Action is list (default), switch, new, close or follow.
	Action string `json:"action,omitempty"`
	// Tab is the tab to switch to or close (close: default the active tab).
	Tab string `json:"tab,omitempty"`
	// URL is what a new tab loads.
	URL string `json:"url,omitempty"`
	// Background opens a new tab without making it active.
	Background bool `json:"background,omitempty"`
	// RunBeforeUnload lets the page's beforeunload handler run on close.
	RunBeforeUnload bool `json:"run_beforeunload,omitempty"`
	// Follow is on (or auto) or off.
	Follow string `json:"follow,omitempty"`
}

// HandleTabs runs a `tabs` tool call. Every action answers with the tab
// list.
func (t *Tracker) HandleTabs(ctx context.Context, req TabsRequest) (TabsResult, error) {
	var err error
	switch req.Action {
	case "", "list":
	case "switch":
		err = t.Switch(ctx, req.Tab)
	case "new":
		_, err = t.Open(ctx, req.URL, req.Background)
	case "close":
		err = t.CloseTab(ctx, req.Tab, req.RunBeforeUnload)
	case "follow":
		err = t.SetFollow(req.Follow)
	default:
		err = action.New(CodeInvalidArgs, fmt.Sprintf("unknown tabs action %q", req.Action), "Use list, switch, new, close or follow.")
	}
	if err != nil {
		return TabsResult{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, titleWait)
	t.RefreshTitles(rctx)
	cancel()
	return t.List(), nil
}

// titleWait bounds reading titles before a tab list.
const titleWait = 2 * time.Second

// List returns the open tabs, oldest first.
func (t *Tracker) List() TabsResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	res := TabsResult{Active: t.active, Follow: "off", Tabs: []TabInfo{}}
	if t.follow {
		res.Follow = "on"
	}
	recs := make([]*tabRec, 0, len(t.tabs))
	for _, r := range t.tabs {
		if !r.closed {
			recs = append(recs, r)
		}
	}
	slices.SortFunc(recs, func(a, b *tabRec) int { return a.created.Compare(b.created) })
	for _, r := range recs {
		res.Tabs = append(res.Tabs, t.infoLocked(r))
	}
	return res
}

func (t *Tracker) infoLocked(r *tabRec) TabInfo {
	i := TabInfo{ID: r.id, Kind: r.kind, URL: t.urlLocked(r), Origin: r.origin, Active: r.id == t.active, TargetID: r.target}
	i.Title, i.TitleAt = t.titleAtLocked(r)
	if r.opener != "" {
		o := r.opener
		i.Opener = &o
	}
	var newest *pendingDialog
	for _, d := range t.pending {
		if d.Tab == r.id && (newest == nil || d.opened.After(newest.opened)) {
			newest = d
		}
	}
	if newest != nil {
		i.Dialog = newest.ID
	}
	return i
}

// TabLine is where a tab came from, as far as the tracker knows, for a tab
// open or closed.
type TabLine struct {
	ID string
	// Opener is the tab that opened it ("" for none known).
	Opener string
	// Inferred is set when Opener was guessed from timing.
	Inferred bool
	// Origin is who opened it (OriginAgent, OriginPage, OriginUser,
	// OriginFedCM).
	Origin string
	// Pred is the tab this one carries on from: it was a page prerendered
	// for Pred, and the browser swapped it in ("" for none).
	Pred    string
	Closed  bool
	Created time.Time
	// Pending is set while the agent's own Open calls run and it is not yet
	// known whether this tab is one of them (Origin is not final).
	Pending bool
}

// Lineage returns every tab the tracker has seen, open and closed, oldest
// first.
func (t *Tracker) Lineage() []TabLine {
	t.mu.Lock()
	defer t.mu.Unlock()
	recs := make([]*tabRec, 0, len(t.tabs))
	for _, r := range t.tabs {
		recs = append(recs, r)
	}
	slices.SortFunc(recs, func(a, b *tabRec) int { return a.created.Compare(b.created) })
	out := make([]TabLine, len(recs))
	for i, r := range recs {
		out[i] = TabLine{ID: r.id, Opener: r.opener, Inferred: r.heuristic, Origin: r.origin, Pred: r.pred, Closed: r.closed, Created: r.created, Pending: r.holdAgent}
	}
	return out
}

// FrameURLs returns, for every open tab, the addresses of its frames as last
// reported (its own page first), from memory: it asks the browser nothing.
func (t *Tracker) FrameURLs() map[string][]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string][]string{}
	for _, r := range t.tabs {
		if !r.closed {
			out[r.id] = []string{t.rawURLLocked(r)}
		}
	}
	for id, n := range t.frames {
		if n.url == "" {
			continue
		}
		if tab := t.ownerTabLocked(id); tab != "" {
			if _, open := out[tab]; open {
				out[tab] = append(out[tab], n.url)
			}
		}
	}
	return out
}

// Tab returns one open tab.
func (t *Tracker) Tab(id string) (TabInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.liveLocked(id)
	if r == nil {
		return TabInfo{}, t.tabErrLocked(id)
	}
	return t.infoLocked(r), nil
}

// ActiveTab returns the agent's active tab id ("" only while no tab is
// open).
func (t *Tracker) ActiveTab() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// Target returns the target of an open tab (the active tab if id is
// empty), for the page engine.
func (t *Tracker) Target(id string) (*targets.Target, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id == "" {
		id = t.active
	}
	r := t.liveLocked(id)
	if r == nil {
		return nil, t.tabErrLocked(id)
	}
	return r.tg, nil
}

// TargetIfFree is Target for a caller the tracker itself may be calling with its lock held (a
// masking hook, see Options.MaskAt): it never waits for the lock. free is false when the lock
// was taken; the caller then goes by what it knows itself.
func (t *Tracker) TargetIfFree(id string) (tg *targets.Target, free bool) {
	if !t.mu.TryLock() {
		return nil, false
	}
	defer t.mu.Unlock()
	if r := t.liveLocked(id); r != nil {
		return r.tg, true
	}
	return nil, true
}

// TabOf returns the tab id of a page target, or "".
func (t *Tracker) TabOf(id target.ID) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.byTarget[id]; r != nil {
		return r.id
	}
	return ""
}

func (t *Tracker) tabErr(id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tabErrLocked(id)
}

func (t *Tracker) tabErrLocked(id string) error {
	if id == "" {
		return action.New(targets.CodeTabClosed, "no tab is open", "Open one with tabs(action=new, url=…).")
	}
	if r := t.tabs[id]; r != nil && r.closed {
		return action.New(targets.CodeTabClosed, fmt.Sprintf("%s is closed", id), t.listHintLocked())
	}
	return action.New(CodeTabNotFound, fmt.Sprintf("there is no tab %s", id), t.listHintLocked())
}

func (t *Tracker) listHintLocked() string {
	var ids []string
	for _, r := range t.tabs {
		if !r.closed {
			ids = append(ids, r.id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return t.tabs[a].created.Compare(t.tabs[b].created) })
	if len(ids) == 0 {
		return "No tab is open; tabs(action=new, url=…) opens one."
	}
	return fmt.Sprintf("Open tabs: %v; you are on %s. tabs(action=list) shows them.", ids, t.active)
}

// Open opens a tab, prepared before it loads url. Unless background, it
// becomes the active tab, and the shown tab of its window. Nothing is
// brought in front of the person's other applications: in a visible
// browser a tab that is to be shown is opened without focus, which opens it
// in a window of its own (see targets.OpenOptions.Focus); a background tab
// opens behind the active tab of the session's window, as a person's does.
func (t *Tracker) Open(ctx context.Context, url string, background bool) (TabInfo, error) {
	if f := t.o.Opening; f != nil {
		if opened := f(ctx); opened != nil {
			defer opened()
		}
	}
	oo := lockedGet(t, func() targets.OpenOptions {
		t.agentOpening++
		no := false
		oo := targets.OpenOptions{Focus: &no, Inactive: background}
		if t.o.Headless && !background {
			oo.Focus = nil
		}
		if t.o.OwnWindow && !t.o.Headless {
			// The session's first tab (or the first after all of its own
			// closed) makes the session's window; later background tabs join
			// it. A headless browser keeps to the window it has: see
			// Options.OwnWindow.
			mine := false
			for _, r := range t.tabs {
				if !r.closed && r.origin == OriginAgent {
					mine = true
					break
				}
			}
			oo.NewWindow = !mine
			oo.Inactive = oo.Inactive && mine
		}
		return oo
	})
	var tg *targets.Target
	var err error
	var out []Notice
	var info TabInfo
	var found bool
	func() {
		// Runs even if opening panics, so agentOpening is never left up.
		defer t.locked(func() { out, info, found = t.openedLocked(tg, background) })
		tg, err = t.m.Open(ctx, url, oo)
	}()
	t.publishAll(out)
	if !found {
		if err == nil {
			err = action.New(targets.CodeTabClosed, "the new tab closed while it was being prepared", "Open it again.")
		}
		return TabInfo{}, agentErr(err, CodeTabCloseFailed, "opening a tab failed", "Retry; tabs(action=list) shows the open tabs.")
	}
	return info, agentErr(err, targets.CodeNavigationFailed, "loading "+url+" failed", "Check the URL and retry.")
}

// openedLocked ends an Open: tg (nil if none opened) becomes the agent's
// tab. It returns the notices to publish and the tab's info.
func (t *Tracker) openedLocked(tg *targets.Target, background bool) (out []Notice, info TabInfo, found bool) {
	t.agentOpening--
	var r *tabRec
	if tg != nil {
		r = t.byTarget[tg.ID()]
	}
	if r != nil {
		// This tab is the agent's own, whatever was guessed when it attached.
		t.unfollowLocked(r)
		if r.open != nil {
			r.open.matched = false // the window.open was someone else's
			r.open = nil
		}
		r.origin, r.opener, r.heuristic, r.holdAgent, r.burst, r.kind = OriginAgent, "", false, false, nil, KindTab
		r.matched, r.openURL = false, ""
		r.held = true
		out = append(out, t.releaseLocked(r, true)...)
		if !background && !r.closed {
			t.active = r.id
			t.stack = nil
			r.lastActive = time.Now()
		}
	}
	if t.agentOpening == 0 {
		// Tabs that attached meanwhile and are not the agent's are reported.
		for _, x := range t.tabs {
			if x.holdAgent {
				x.holdAgent = false
				out = append(out, t.releaseLocked(x, false)...)
			}
		}
	}
	t.recordLocked(out)
	t.notifyLocked()
	if r != nil {
		info, found = t.infoLocked(r), true
	}
	return out, info, found
}

// Switch makes a tab the agent's active tab and the visible tab of its
// window.
func (t *Tracker) Switch(ctx context.Context, id string) error {
	var r *tabRec
	if err := lockedGet(t, func() error {
		if r = t.liveLocked(id); r == nil {
			return t.tabErrLocked(id)
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := cdproto.Call(ctx, t.conn.Browser(), target.ActivateTarget, target.ActivateTargetParams{TargetID: r.target}); err != nil {
		return agentErr(err, CodeTabNotFound, "switching to "+id+" failed", "tabs(action=list) shows the open tabs.")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r.closed {
		return t.tabErrLocked(id)
	}
	t.active = id
	t.stack = nil // the agent chose; closing this tab no longer unwinds popups
	r.lastActive = time.Now()
	t.notifyLocked()
	return nil
}

// CloseTab closes a tab (the active tab if id is empty) and waits until it
// is gone. Without runBeforeUnload the page's beforeunload handler is
// skipped. If the active tab closes, the agent moves to the tab it came
// from.
func (t *Tracker) CloseTab(ctx context.Context, id string, runBeforeUnload bool) error {
	var r *tabRec
	if err := lockedGet(t, func() error {
		if id == "" {
			id = t.active
		}
		if r = t.liveLocked(id); r == nil {
			return t.tabErrLocked(id)
		}
		t.agentClosing[r.target] = true
		return nil
	}); err != nil {
		return err
	}
	var err error
	if runBeforeUnload {
		_, err = cdproto.Call(ctx, r.tg.Session(), page.Close, cdproto.Empty{})
	} else {
		_, err = cdproto.Call(ctx, t.conn.Browser(), target.CloseTarget, target.CloseTargetParams{TargetID: r.target})
	}
	if err != nil {
		t.locked(func() { delete(t.agentClosing, r.target) })
		return agentErr(err, CodeTabCloseFailed, "closing "+id+" failed", "tabs(action=list) shows whether it is still open.")
	}
	var blocked bool
	closed := t.waitUntil(ctx, time.Now().Add(callTimeout), func() bool {
		if r.closed {
			return true
		}
		for _, d := range t.pending {
			if d.Tab == id && d.Kind == DialogJS {
				blocked = true
				return true
			}
		}
		return false
	})
	if ctx.Err() != nil {
		return ctxErr(ctx, "closing "+id)
	}
	if blocked {
		return t.Blocked(id)
	}
	if !closed {
		return action.New(CodeTabCloseFailed, fmt.Sprintf("%s did not close", id), "tabs(action=list) shows whether it is still open.")
	}
	return nil
}

// SetFollow turns popup follow mode on ("on" or "auto") or off.
func (t *Tracker) SetFollow(mode string) error {
	var on bool
	switch mode {
	case "on", "auto", "true":
		on = true
	case "off", "false":
	default:
		return action.New(CodeInvalidArgs, fmt.Sprintf("follow must be on or off, not %q", mode), "tabs(action=follow, follow=on|off)")
	}
	t.locked(func() {
		t.follow = on
		t.notifyLocked()
	})
	return nil
}

// Mark is taken before an agent action, for Settle.
type Mark struct {
	Tab       string
	At        time.Time
	tabEpoch  uint64
	openEpoch uint64
}

// BeginAction notes that the agent is about to act on tab (the active tab
// if empty). A tab that appears with no opener moments later is taken to be
// opened by this action.
func (t *Tracker) BeginAction(tab string) Mark {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tab == "" {
		tab = t.active
	}
	now := time.Now()
	t.lastInput = inputMark{tab: tab, at: now}
	return Mark{Tab: tab, At: now, tabEpoch: t.tabEpoch, openEpoch: t.openEpoch}
}

// Settle waits briefly after an action for what it opened: if a popup or
// tab appears within the settle window, until it committed its first page;
// if a followed popup closed, until the agent is back on the opener and the
// opener settled. It returns at once when nothing happened. Popups that
// come later are still followed and show up in the next notices.
func (t *Tracker) Settle(ctx context.Context, mk Mark) {
	started := t.waitUntil(ctx, time.Now().Add(t.o.SettleWindow), func() bool {
		if r := t.tabs[mk.Tab]; r != nil && r.closed {
			return true // the action closed its own tab (a popup finishing)
		}
		return t.tabEpoch > mk.tabEpoch || t.openEpoch > mk.openEpoch || t.returning > 0
	})
	if !started {
		return
	}
	t.waitUntil(ctx, time.Now().Add(t.o.PopupLoadWait), func() bool {
		if t.returning > 0 {
			return false
		}
		for _, r := range t.tabs {
			if r.closed || r.created.Before(mk.At) {
				continue
			}
			if r.held && !r.holdAgent {
				return false // its notice is about to go out
			}
			if r.opener != mk.Tab && r.origin != OriginFedCM {
				continue
			}
			if u := r.url; u == "" || u == "about:blank" {
				return false
			}
		}
		for _, wo := range t.opens {
			if wo.tab == mk.Tab && !wo.matched && !wo.at.Before(mk.At) {
				return false
			}
		}
		return true
	})
}

// CheckRef refuses a ref taken from a snapshot of refTab when the agent's
// active tab is another one, so a ref never acts on the wrong tab. A ref
// with no tab is refused too.
func (t *Tracker) CheckRef(ref, refTab string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if refTab == "" {
		return action.New(CodeInvalidArgs, fmt.Sprintf("%s is not tied to a tab", ref),
			fmt.Sprintf("Take a new snapshot of %s and use its refs.", t.active))
	}
	if refTab == t.active {
		return nil
	}
	why := ""
	if r := t.tabs[t.active]; r != nil && r.opener == refTab && r.followed {
		why = fmt.Sprintf(" (popup opened by %s)", refTab)
	}
	if r := t.tabs[refTab]; r != nil && r.closed {
		return action.New(targets.CodeTabClosed, fmt.Sprintf("%s belongs to %s, which is closed", ref, refTab),
			fmt.Sprintf("Use refs from a snapshot of %s, the tab you are on.", t.active))
	}
	return action.New(CodeTabSwitched, fmt.Sprintf("%s belongs to %s but you are now on %s%s", ref, refTab, t.active, why),
		fmt.Sprintf("Use refs from a snapshot of %s, or tabs(action=switch, tab=%s).", t.active, refTab))
}

// Changed returns a channel that is closed at the tracker's next state
// change (a tab, dialog or download event).
func (t *Tracker) Changed() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed
}
