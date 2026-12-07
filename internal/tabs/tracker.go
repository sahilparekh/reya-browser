// Package tabs is the agent's view of a browser's tabs and of the browser
// UI that pages can raise.
//
// A Tracker sits on top of a targets.Manager for one browser. It gives every
// page target a short id (t1, t2 …, never reused), remembers which tab opened
// which, and keeps the agent's active tab. It also handles the things a page
// can raise besides its own content:
//
//   - Popups and new tabs. In follow mode (the default) a tab opened by the
//     active tab becomes the active tab, and when it closes the agent is
//     back on its opener, after the opener finished the navigation the
//     popup caused. Several tabs from one action are listed, not followed.
//   - JavaScript dialogs (alert, confirm, prompt, beforeunload): answered by
//     policy, or held as pending for the agent, never left blocking a page
//     without a notice.
//   - Federated sign-in dialogs (FedCM account choosers), through the
//     browser's FedCm domain.
//   - File choosers: always intercepted, so no OS picker opens; files are
//     set with DOM.setFileInputFiles, only from allowed folders, and the
//     browser is given private copies made after the check.
//   - Downloads: saved into the session's own folder under a safe,
//     collision-free name.
//
// Everything is reported as a Notice (one line of text plus data) that the
// action layer hands to the agent with its next result, and as an event on
// the bus. Nothing here runs script in a page's main world, and every CDP
// call goes through package cdp's policy.
package tabs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/fedcm"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Tab kinds and origins.
const (
	KindTab   = "tab"
	KindPopup = "popup"

	OriginAgent = "agent" // opened through the tracker
	OriginPage  = "page"  // opened by a page (window.open, target=_blank)
	OriginUser  = "user"  // opened by something else (a person, another client)
	OriginFedCM = "fedcm" // opened by a sign-in dialog (the provider's login page)
)

// maxNotices bounds the notices kept for reading.
const maxNotices = 512

// workQueue is the size of the worker's queue.
const workQueue = 256

// callTimeout bounds calls the tracker makes on its own (policy answers).
const callTimeout = 10 * time.Second

// tabRec is one tab.
type tabRec struct {
	id        string
	target    target.ID
	tg        *targets.Target
	opener    string
	kind      string
	origin    string
	created   time.Time
	followed  bool
	heuristic bool // the opener was inferred from timing
	closed    bool
	closedBy  string

	url, title string
	// titleAt is the address the browser told the title with, and titleDoc the number of
	// documents the tab had loaded (docs) when it did: a title belongs to the page it was
	// told for, which is not always the one the tab shows by now (titleAtLocked).
	titleAt    string
	titleDoc   uint64
	docs       uint64
	loading    bool
	navSeq     uint64 // main-frame navigations started
	lastActive time.Time
	openURL    string // the URL window.open asked for
	matched    bool   // a window.open was matched to this tab
	open       *windowOpen
	pred       string // the tab whose prerendered page this tab is (see preOwner)
	downloads  []string
	burst      []string // the tabs of a burst this tab completed

	// directiveAt is the last moment the tab's own page committed an address with a text
	// directive (targets.HasTextDirective), and directiveDoc says the page it shows now was
	// reached with one. See TextDirective.
	directiveAt  time.Time
	directiveDoc bool

	// held: the tab.opened notice waits, for a window.open that tells what
	// the tab is (at most until holdUntil), or, with holdAgent, until the
	// agent's own Open calls finished and it is known whether this is one
	// of them.
	held      bool
	holdAgent bool
	holdUntil time.Time
}

// frameNode is one frame of a tab's frame tree.
type frameNode struct {
	parent cdproto.FrameID
	url    string
	owner  target.ID // the target whose session reported it
}

// windowOpen is a window.open a page made.
type windowOpen struct {
	tab      string
	url      string
	features []string
	gesture  bool
	at       time.Time
	matched  bool
}

// inputMark is the last agent action.
type inputMark struct {
	tab string
	at  time.Time
}

// Tracker follows the tabs of one browser. Its methods are safe for
// concurrent use.
type Tracker struct {
	conn *cdp.Conn
	m    *targets.Manager
	o    Options
	log  *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	work   chan func()

	mu        sync.Mutex
	changed   chan struct{}
	closed    bool
	closing   bool // the owner is shutting down: no replacement tabs
	started   bool
	tabs      map[string]*tabRec
	byTarget  map[target.ID]*tabRec
	nextTab   int
	active    string
	stack     []string // openers to return to, innermost last
	follow    bool
	tabEpoch  uint64 // tabs registered so far
	openEpoch uint64 // window.open calls seen so far

	destroyed    map[target.ID]bool
	prerender    map[target.ID]*targets.Target
	preOwner     map[target.ID]string // prerendered page → the tab it was prerendered for
	frameParent  map[cdproto.FrameID]target.ID
	frames       map[cdproto.FrameID]*frameNode
	lastInput    inputMark
	agentOpening int // Open calls running
	agentClosing map[target.ID]bool
	opens        []*windowOpen
	returning    int
	removers     map[target.ID][]func()
	watched      map[target.ID]bool // handlers installed
	setUp        map[target.ID]bool // interception and FedCM on
	browserRm    []func()
	attachRm     func()
	snaps        map[string][]string // tab → folders of upload copies

	pending        map[string]*pendingDialog
	dialogSeq      map[string]int
	chooserWaiters map[string][]chan chooserEvent
	fedcmLogin     map[string]time.Time

	notices   []Notice
	noticeSeq uint64
	taken     uint64

	dl downloadState

	resetOnce sync.Once

	// fault, set only by tests, is called inside locked sections and may
	// panic there, to prove a panic never leaves t.mu held.
	fault atomic.Pointer[func(where string)]
}

// locked runs fn with t.mu held and releases it however fn ends: a panic
// in fn (recovered further up) never leaves the tracker locked. Every
// section that holds t.mu goes through it or through a deferred unlock.
func (t *Tracker) locked(fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn()
}

// committed records the address the tab's own page committed: whether it carries a text
// directive.
func (r *tabRec) committed(u string) {
	if targets.HasTextDirective(u) {
		r.directiveAt, r.directiveDoc = time.Now(), true
		return
	}
	r.directiveDoc = false
}

// TextDirective reports the last moment the own page of tab committed an address with a text
// directive ("#:~:text=…"; the zero time when it never did), and whether the page it shows now
// was reached with one. The browser looked for the directive's text in such a page, in what its
// fields hold too, and scrolled to it: where the page stands answers whether the text is there.
// The moment is taken from the page's own navigation events and from the browser's record of
// the tab's address, which is what tells of a directive taken inside the page (a link to
// "#:~:text=…" on the page itself).
func (t *Tracker) TextDirective(tab string) (at time.Time, current bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.tabs[tab]; r != nil {
		return r.directiveAt, r.directiveDoc
	}
	return time.Time{}, false
}

// lockedGet is locked for a section that computes a value.
func lockedGet[T any](t *Tracker, fn func() T) T {
	t.mu.Lock()
	defer t.mu.Unlock()
	return fn()
}

// faultPoint calls the test fault hook, if any; where names the section.
func (t *Tracker) faultPoint(where string) {
	if f := t.fault.Load(); f != nil {
		(*f)(where)
	}
}

// New returns a tracker for the browser behind m. It adds its init hook to
// m and listens on the browser session, so create it before m.Start: then
// every tab, including the first, is prepared before it runs. Call Start
// once m has started.
func New(conn *cdp.Conn, m *targets.Manager, o Options) *Tracker {
	o.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tracker{
		conn: conn, m: m, o: o, log: o.Logger, ctx: ctx, cancel: cancel,
		work:    make(chan func(), workQueue),
		changed: make(chan struct{}),
		tabs:    map[string]*tabRec{}, byTarget: map[target.ID]*tabRec{},
		follow:    !o.NoFollow,
		destroyed: map[target.ID]bool{}, frames: map[cdproto.FrameID]*frameNode{}, snaps: map[string][]string{},
		prerender: map[target.ID]*targets.Target{}, preOwner: map[target.ID]string{}, frameParent: map[cdproto.FrameID]target.ID{},
		agentClosing: map[target.ID]bool{}, removers: map[target.ID][]func(){},
		watched: map[target.ID]bool{}, setUp: map[target.ID]bool{},
		pending: map[string]*pendingDialog{}, dialogSeq: map[string]int{},
		chooserWaiters: map[string][]chan chooserEvent{}, fedcmLogin: map[string]time.Time{},
	}
	t.dl.init()
	t.wg.Add(1)
	go t.worker()
	for key := range o.FedCM.AutoSelect {
		if _, _, ok := parseAutoRule(key); !ok {
			t.log.Warn("tabs: an automatic sign-in rule needs a site and a provider (\"https://site.example idp.example\"); it is ignored", "rule", key)
		}
	}
	// Handlers go in as a target attaches, before its first event; the
	// hook sets the target up while it is paused.
	t.attachRm = m.AddOnAttach(func(tg *targets.Target) {
		defer t.recoverPanic("watching a tab")
		if typ := tg.Type(); typ == "page" || typ == "iframe" {
			t.watch(tg)
		}
	})
	m.AddHook(targets.Hook{Name: "tabs", Priority: targets.PriorityTabs, Types: []string{"page", "iframe"}, Run: t.setup})
	t.browserRm = t.watchBrowser(conn.Browser())
	go func() {
		select {
		case <-conn.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return t
}

// Start finishes setting up: it turns on download handling (if a download
// directory is set), prepares tabs that were attached before the tracker
// existed, waits for the tabs already open, and opens a blank tab if there
// is none, so the session always has an active tab.
func (t *Tracker) Start(ctx context.Context) error {
	if err := t.startDownloads(ctx); err != nil {
		return err
	}
	for _, info := range t.m.Pages() {
		if !info.Attached {
			continue
		}
		tg := t.m.Target(info.TargetID)
		if tg == nil {
			continue
		}
		select {
		case <-tg.Ready():
		case <-ctx.Done():
			return ctx.Err()
		}
		if !lockedGet(t, func() bool { return t.watched[tg.ID()] }) {
			// Attached before the tracker existed: watch and set it up now
			// (it already runs, so its earliest events are gone).
			t.watch(tg)
			if err := t.setup(ctx, tg); err != nil {
				t.log.Warn("tabs: preparing an existing tab failed", "target", tg.ID(), "err", err)
			}
		}
	}
	var open bool
	var ntp *tabRec
	t.locked(func() {
		t.started = true
		// With a window of its own the session opens a first tab of its
		// own (there, unless headless) and leaves the tabs already open to
		// their owner.
		open = t.liveCountLocked() == 0 || t.o.OwnWindow
		if t.active == "" && !open {
			t.active = t.mruLocked("")
		}
		if r := t.tabs[t.active]; r != nil && !open && isNewTabPage(t.rawURLLocked(r)) {
			ntp = r
		}
	})
	if open {
		if _, err := t.Open(ctx, "", false); err != nil {
			return err
		}
	}
	if ntp != nil {
		// The browser's new-tab page loads content of its own (suggestions,
		// images): the session starts from a blank page instead.
		if _, err := cdproto.Call(ctx, ntp.tg.Session(), page.Navigate, page.NavigateParams{URL: "about:blank"}); err != nil {
			t.log.Warn("tabs: leaving the new-tab page failed", "err", err)
		}
	}
	return nil
}

// Closing tells the tracker that its owner is shutting the session down:
// tabs that close from now on are not replaced (the tracker otherwise keeps
// one tab open). Call it before closing the session's tabs; Close implies
// it.
func (t *Tracker) Closing() {
	t.locked(func() { t.closing = true })
}

// CancelClosing undoes Closing when the shutdown it announced did not
// happen (the close was refused): tabs that close from now on are replaced
// again. It does not reopen a tracker that was closed.
func (t *Tracker) CancelClosing() {
	t.locked(func() { t.closing = false })
}

func (t *Tracker) shuttingDown() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.shuttingDownLocked()
}

// shuttingDownLocked reports whether the tracker or its browser is going
// away.
func (t *Tracker) shuttingDownLocked() bool {
	if t.closing || t.closed || t.ctx.Err() != nil {
		return true
	}
	select {
	case <-t.conn.Done():
		return true
	default:
		return false
	}
}

// closeTimeout bounds each clean-up call Close makes.
const closeTimeout = 2 * time.Second

// Close stops tracking: dialogs held for the agent are dismissed (nobody is
// left to answer them), file-chooser interception and FedCM are switched
// off again, upload copies are removed, handlers are removed and timers
// stop. Tabs stay open, and the state stays readable.
func (t *Tracker) Close() {
	var rms []func()
	var cleanup []func(context.Context)
	var dirs []string
	first := func() (first bool) {
		// A panic here still leaves the tracker closed, and what was
		// collected is still undone.
		defer func() {
			if r := recover(); r != nil {
				t.recoverInto(r, "closing")
				first = true
			}
		}()
		return lockedGet(t, func() bool { return t.closeStateLocked(&rms, &cleanup, &dirs) })
	}()
	if !first {
		return
	}

	// Best effort, all at once, each bounded.
	var cw sync.WaitGroup
	for _, fn := range cleanup {
		cw.Add(1)
		go func() {
			defer cw.Done()
			defer t.recoverPanic("closing")
			ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
			defer cancel()
			fn(ctx)
		}()
	}
	cw.Wait()
	removeAll(dirs)
	t.cancel()
	for _, rm := range rms {
		t.run("closing", rm)
	}
	t.wg.Wait()
}

// closeStateLocked marks the tracker closed and collects what Close
// undoes; it reports false when Close already ran.
func (t *Tracker) closeStateLocked(rmsOut *[]func(), cleanupOut *[]func(context.Context), dirsOut *[]string) bool {
	if t.closed {
		return false
	}
	t.closed = true
	// Whatever happens below, the collected clean-up still runs.
	var rms []func()
	var cleanup []func(context.Context)
	var dirs []string
	defer func() { *rmsOut, *cleanupOut, *dirsOut = rms, cleanup, dirs }()
	rms = append(rms, t.browserRm...)
	if t.attachRm != nil {
		rms = append(rms, t.attachRm)
	}
	for _, r := range t.removers {
		rms = append(rms, r...)
	}
	t.removers = map[target.ID][]func(){}
	for _, p := range t.pending {
		if p.timer != nil {
			p.timer.Stop()
		}
		if fn := closeAnswer(p); fn != nil {
			cleanup = append(cleanup, fn)
		}
	}
	for id := range t.setUp {
		var s *cdp.Session
		isPage := false
		if r := t.byTarget[id]; r != nil && !r.closed {
			s, isPage = r.tg.Session(), true
		} else if tg := t.m.Target(id); tg != nil {
			s, isPage = tg.Session(), tg.Type() == "page"
		}
		if s == nil || s.Err() != nil {
			continue
		}
		cleanup = append(cleanup, func(ctx context.Context) {
			_, _ = cdproto.Call(ctx, s, page.SetInterceptFileChooserDialog, page.SetInterceptFileChooserDialogParams{Enabled: false})
		})
		if isPage && !t.o.FedCM.Disabled {
			cleanup = append(cleanup, func(ctx context.Context) { _, _ = cdproto.Call(ctx, s, fedcm.Disable, cdproto.Empty{}) })
		}
	}
	for tab := range t.snaps {
		dirs = append(dirs, t.dropSnapshotsLocked(tab)...)
	}
	t.notifyLocked()
	return true
}

// worker runs CDP calls that event handlers must not make on a dispatcher
// goroutine, in order.
func (t *Tracker) worker() {
	defer t.wg.Done()
	for {
		select {
		case fn := <-t.work:
			t.run("a queued task", fn)
		case <-t.ctx.Done():
			return
		}
	}
}

// run calls fn; a panic in it is logged and published, never fatal.
func (t *Tracker) run(what string, fn func()) {
	defer t.recoverPanic(what)
	fn()
}

// recoverPanic, deferred, turns a panic into a logged error and an
// EventInternalError on the bus: nothing a page controls may take the
// process down.
func (t *Tracker) recoverPanic(what string) {
	if r := recover(); r != nil {
		t.recoverInto(r, what)
	}
}

// recoverInto reports a recovered panic r.
func (t *Tracker) recoverInto(r any, what string) {
	t.log.Error("tabs: internal error", "in", what, "panic", r, "stack", string(debug.Stack()))
	t.publish(Notice{Type: EventInternalError, Text: "internal error in " + what,
		Data: map[string]any{"in": what, "error": fmt.Sprint(r)}})
}

// safe wraps an event handler with recoverPanic.
func (t *Tracker) safe(what string, fn func(cdp.Event)) func(cdp.Event) {
	return func(ev cdp.Event) {
		defer t.recoverPanic(what)
		fn(ev)
	}
}

// after is time.AfterFunc with recoverPanic.
func (t *Tracker) after(d time.Duration, what string, fn func()) *time.Timer {
	return time.AfterFunc(d, func() { t.run(what, fn) })
}

// do queues fn on the worker. It never blocks an event handler: when the
// queue is full fn runs on its own goroutine.
func (t *Tracker) do(fn func()) {
	select {
	case t.work <- fn:
	default:
		t.spawn(fn)
	}
}

// goLocked runs fn on a goroutine that Close waits for. t.mu must be held;
// once Close began nothing new starts (so the WaitGroup is never added to
// while Close waits on it). A panic in fn is recovered.
func (t *Tracker) goLocked(fn func()) bool {
	if t.closed {
		return false
	}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		t.run("a background task", fn)
	}()
	return true
}

// spawn is goLocked for callers that do not hold t.mu.
func (t *Tracker) spawn(fn func()) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.goLocked(fn)
}

// callCtx returns a context for a call the tracker makes on its own.
func (t *Tracker) callCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.ctx, callTimeout)
}

func (t *Tracker) notifyLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// waitUntil waits until cond (called with t.mu held) is true, ctx ends or
// deadline passes (zero: no deadline). It reports whether cond held.
func (t *Tracker) waitUntil(ctx context.Context, deadline time.Time, cond func() bool) bool {
	var timer <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return lockedGet(t, cond)
		}
		tm := time.NewTimer(d)
		defer tm.Stop()
		timer = tm.C
	}
	for {
		var ok, closed bool
		var ch chan struct{}
		t.locked(func() { ok, ch, closed = cond(), t.changed, t.closed })
		if ok {
			return true
		}
		if closed {
			return false
		}
		select {
		case <-ch:
		case <-timer:
			return lockedGet(t, cond)
		case <-ctx.Done():
			return false
		case <-t.ctx.Done():
			return false
		}
	}
}

// emit records notices for the agent and publishes them.
func (t *Tracker) emit(ns ...Notice) {
	if len(ns) == 0 {
		return
	}
	t.locked(func() { t.recordLocked(ns) })
	t.publishAll(ns)
}

// recordLocked numbers notices and keeps them for the agent; publish them
// with publishAll once t.mu is released. Recording under the lock keeps
// their order with other changes made under it.
func (t *Tracker) recordLocked(ns []Notice) {
	for i := range ns {
		if ns[i].stamp == 0 {
			ns[i].stamp = t.o.Known.Now()
		}
		if ns[i].busOnly {
			continue
		}
		t.noticeSeq++
		ns[i].Seq = t.noticeSeq
		t.notices = append(t.notices, ns[i])
	}
	if over := len(t.notices) - maxNotices; over > 0 {
		t.notices = slices.Delete(t.notices, 0, over)
	}
	t.notifyLocked()
}

func (t *Tracker) publishAll(ns []Notice) {
	for _, n := range ns {
		t.publish(n)
	}
}

// publish sends a notice to the bus only.
func (t *Tracker) publish(n Notice) {
	if t.o.Bus == nil {
		return
	}
	data := map[string]any{"text": n.Text}
	for k, v := range n.Data {
		data[k] = v
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.log.Warn("tabs: event data does not encode", "type", n.Type, "err", err)
		return
	}
	t.o.Bus.Publish(events.Event{Session: t.o.Session, Tab: n.Tab, Type: n.Type, Data: raw, Stamp: n.stamp})
}

func decode[T any](raw jsonv2.Value) (T, bool) {
	var v T
	err := jsonv2.Unmarshal(raw, &v, jsonv2.AllowInvalidUTF8(true))
	return v, err == nil
}

// liveCountLocked counts open tabs.
func (t *Tracker) liveCountLocked() int {
	n := 0
	for _, r := range t.tabs {
		if !r.closed {
			n++
		}
	}
	return n
}

// mruLocked returns the most recently active open tab other than except.
func (t *Tracker) mruLocked(except string) string {
	var best *tabRec
	for _, r := range t.tabs {
		if r.closed || r.id == except {
			continue
		}
		if best == nil || r.lastActive.After(best.lastActive) ||
			(r.lastActive.Equal(best.lastActive) && r.created.After(best.created)) {
			best = r
		}
	}
	if best == nil {
		return ""
	}
	return best.id
}

// liveLocked returns the open tab with id, or nil.
func (t *Tracker) liveLocked(id string) *tabRec {
	if r := t.tabs[id]; r != nil && !r.closed {
		return r
	}
	return nil
}

// urlLocked returns a tab's current URL; the browser's own new-tab page
// counts as about:blank.
func (t *Tracker) urlLocked(r *tabRec) string {
	u := t.rawURLLocked(r)
	if isNewTabPage(u) {
		return "about:blank"
	}
	return u
}

// rawURLLocked returns a tab's current URL as the browser reports it.
func (t *Tracker) rawURLLocked(r *tabRec) string {
	if r.url != "" {
		return r.url
	}
	if info, ok := t.m.Get(r.target); ok {
		return info.URL
	}
	return ""
}

// titleLocked returns a tab's title ("" for a blank or new-tab page).
func (t *Tracker) titleLocked(r *tabRec) string {
	title, _ := t.titleAtLocked(r)
	return title
}

// titleAtLocked returns a tab's title and the address the browser told it with. The address
// of a tab comes from its page's own events and its title from the browser's, so for a moment
// after the tab loads a new document the two are of different pages. A title is judged by the
// address it was told with (TabInfo.TitleAt). One that was told before the tab's newest
// document, for another address than the tab shows, is the title of a page that is gone: it
// is not given, whatever it says, until the browser tells the new one.
func (t *Tracker) titleAtLocked(r *tabRec) (title, at string) {
	if t.urlLocked(r) == "about:blank" {
		return "", ""
	}
	raw := t.rawURLLocked(r)
	if r.title != "" {
		if r.titleDoc != r.docs && !sameDocAddress(r.titleAt, raw) {
			return "", ""
		}
		return r.title, r.titleAt
	}
	if info, ok := t.m.Get(r.target); ok && (r.docs == 0 || sameDocAddress(info.URL, raw)) {
		return info.Title, info.URL
	}
	return "", ""
}

// sameDocAddress compares two addresses of a page without their fragments. An address that
// is not known is not told apart.
func sameDocAddress(a, b string) bool {
	cut := func(s string) string {
		if i := strings.IndexByte(s, '#'); i >= 0 {
			s = s[:i]
		}
		return strings.TrimSpace(s)
	}
	return a == "" || b == "" || cut(a) == cut(b)
}

// isNewTabPage reports whether u is a browser's own new-tab page, which
// the session treats as blank.
func isNewTabPage(u string) bool {
	u = strings.ToLower(strings.TrimSuffix(u, "/"))
	switch u {
	case "chrome://newtab", "chrome://new-tab-page", "chrome-search://local-ntp/local-ntp.html",
		"chrome://new-tab-page-third-party", "edge://newtab", "about:newtab", "brave://newtab":
		return true
	}
	return strings.HasPrefix(u, "chrome-search://local-ntp")
}

// refreshTitle reads a tab's title from the browser, which does not always
// report title changes by itself.
func (t *Tracker) refreshTitle(ctx context.Context, r *tabRec) {
	docs := lockedGet(t, func() uint64 { return r.docs })
	res, err := cdproto.Call(ctx, t.conn.Browser(), target.GetTargetInfo, target.GetTargetInfoParams{TargetID: r.target})
	if err != nil || res.TargetInfo == nil {
		return
	}
	t.locked(func() {
		if r.closed || docs < r.titleDoc {
			return // told for an older document than the title the tab has
		}
		// The answer is of the document the tab had when it was asked for, at the latest.
		r.titleAt, r.titleDoc = res.TargetInfo.URL, docs
		if r.title != res.TargetInfo.Title {
			r.title = res.TargetInfo.Title
			t.notifyLocked()
		}
	})
}

// RefreshTitles reads the titles of every open tab from the browser (a page
// may set its title by script at any time, and the browser does not always
// say so). HandleTabs calls it before listing.
func (t *Tracker) RefreshTitles(ctx context.Context) {
	var recs []*tabRec
	t.locked(func() {
		for _, r := range t.tabs {
			if !r.closed {
				recs = append(recs, r)
			}
		}
	})
	var wg sync.WaitGroup
	for _, r := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer t.recoverPanic("reading a title")
			t.refreshTitle(ctx, r)
		}()
	}
	wg.Wait()
}

// ownerTabLocked returns the tab a frame belongs to: a page's main frame
// (whose id is the target id), a frame inside it, or a cross-site frame
// attached as its own target under it.
func (t *Tracker) ownerTabLocked(frame cdproto.FrameID) string {
	for range 32 {
		if frame == "" {
			return ""
		}
		id := target.ID(frame)
		if r := t.byTarget[id]; r != nil {
			return r.id
		}
		if p, ok := t.frameParent[frame]; ok && p != id {
			frame = cdproto.FrameID(p)
			continue
		}
		info, ok := t.m.Get(id)
		if !ok || info.ParentSession == "" {
			return ""
		}
		pt := t.m.BySession(info.ParentSession)
		if pt == nil {
			return ""
		}
		frame = cdproto.FrameID(pt.ID())
	}
	return ""
}

// skipPage reports whether a page target is not a tab of the agent's.
func skipPage(u string) bool {
	return strings.HasPrefix(u, "devtools://") || strings.HasPrefix(u, "chrome-extension://") ||
		strings.HasPrefix(u, "chrome-untrusted://")
}

// isPopupFeatures reports whether window.open features ask for a popup
// window rather than a tab.
func isPopupFeatures(features []string) bool {
	for _, f := range features {
		f = strings.ToLower(f)
		for _, k := range []string{"width", "height", "left", "top", "popup", "innerwidth", "innerheight"} {
			if strings.HasPrefix(f, k) {
				return true
			}
		}
	}
	return false
}

// register makes a tab of a page target as it attaches, and decides
// whether to follow it.
func (t *Tracker) register(tg *targets.Target) {
	var out []Notice
	t.locked(func() { out = t.registerLocked(tg) })
	t.publishAll(out)
}

// registerLocked is register's locked part; it returns the notices to
// publish.
func (t *Tracker) registerLocked(tg *targets.Target) []Notice {
	info := tg.Info()
	if t.closed || t.byTarget[tg.ID()] != nil {
		return nil
	}
	t.faultPoint("register")
	if info.Subtype == "prerender" {
		t.prerender[tg.ID()] = tg
		return nil
	}
	delete(t.prerender, tg.ID())
	pred := t.preOwner[tg.ID()]
	delete(t.preOwner, tg.ID())
	if skipPage(info.URL) {
		return nil
	}
	now := time.Now()
	t.nextTab++
	t.tabEpoch++
	rec := &tabRec{
		id: fmt.Sprintf("t%d", t.nextTab), target: tg.ID(), tg: tg, kind: KindTab, origin: OriginUser,
		created: now, url: info.URL, title: info.Title, titleAt: info.URL, lastActive: time.Time{}, pred: pred,
	}
	rec.committed(info.URL)
	t.tabs[rec.id] = rec
	t.byTarget[rec.target] = rec

	switch {
	case !t.started && t.liveCountLocked() == 1 && t.agentOpening == 0 && !t.o.OwnWindow:
		// The browser's first tab.
		rec.origin = OriginAgent
	default:
		// A tab with no opener while the agent opens tabs is probably the
		// agent's own: Open tells once it returns. Until then its notice
		// waits, and timing is not used to guess an opener.
		rec.holdAgent = t.agentOpening > 0 && info.OpenerID == ""
		t.resolveOpenerLocked(rec, info)
	}
	if t.active == "" && rec.origin == OriginAgent {
		t.active = rec.id
		rec.lastActive = now
	}
	var out []Notice
	if rec.origin == OriginAgent {
		n := t.openedNoticeLocked(rec)
		n.busOnly = true
		out = append(out, n)
	} else {
		t.followLocked(rec)
		// The other tabs of a burst are reported before the burst notice.
		for _, id := range rec.burst {
			if o := t.tabs[id]; o != nil && o != rec {
				out = append(out, t.releaseLocked(o, true)...)
			}
		}
		// Wait briefly for the window.open that says what this tab is.
		waitOpen := rec.opener != "" && !rec.matched && rec.origin == OriginPage
		if waitOpen || rec.holdAgent {
			rec.held = true
			rec.holdUntil = now.Add(t.o.SettleWindow)
			if waitOpen {
				t.goLocked(func() { t.releaseWhenOpened(rec) })
			}
		} else {
			out = append(out, t.openedNoticeLocked(rec))
		}
	}
	if t.destroyed[tg.ID()] {
		delete(t.destroyed, tg.ID())
		out = append(out, t.closeLocked(rec, "page")...)
	}
	t.recordLocked(out)
	return out
}

// releaseWhenOpened releases rec's held notice once a window.open matched
// it, it closed, or the hold ran out.
func (t *Tracker) releaseWhenOpened(rec *tabRec) {
	t.waitUntil(t.ctx, rec.holdUntil, func() bool { return !rec.held || rec.matched || rec.closed })
	var out []Notice
	t.locked(func() {
		out = t.releaseLocked(rec, false)
		t.recordLocked(out)
	})
	t.publishAll(out)
}

// releaseLocked returns rec's held tab.opened notice when it may go out
// (force: always, as when the tab closes).
func (t *Tracker) releaseLocked(rec *tabRec, force bool) []Notice {
	if !rec.held || (!force && rec.holdAgent) {
		return nil
	}
	rec.held = false
	n := t.openedNoticeLocked(rec)
	if rec.origin == OriginAgent {
		n.busOnly = true
	}
	return []Notice{n}
}

// resolveOpenerLocked finds who opened rec: the browser's opener id (a page
// or a frame inside one), the opener frame, a sign-in dialog of a tab, a
// window.open a page made moments before, or, for a tab with no opener at
// all, an agent action moments before.
func (t *Tracker) resolveOpenerLocked(rec *tabRec, info targets.Info) {
	if info.OpenerID != "" {
		if o := t.ownerTabLocked(cdproto.FrameID(info.OpenerID)); o != "" {
			rec.opener, rec.origin = o, OriginPage
			t.matchOpenLocked(rec, nil)
			return
		}
	}
	if info.OpenerFrameID != "" {
		if o := t.ownerTabLocked(info.OpenerFrameID); o != "" {
			rec.opener, rec.origin = o, OriginPage
			t.matchOpenLocked(rec, nil)
			return
		}
	}
	now := time.Now()
	// A sign-in dialog opens the provider's login page with no opener.
	var fedTab string
	var fedAt time.Time
	for tab, at := range t.fedcmLogin {
		if now.Sub(at) <= DefaultBlockedAfter && t.liveLocked(tab) != nil && at.After(fedAt) {
			fedTab, fedAt = tab, at
		}
	}
	if fedTab == "" && info.OpenerID == "" {
		for _, p := range t.pending {
			if p.Kind == DialogFedCM && t.liveLocked(p.Tab) != nil && p.opened.After(fedAt) {
				fedTab, fedAt = p.Tab, p.opened
			}
		}
	}
	if fedTab != "" {
		rec.opener, rec.origin, rec.kind = fedTab, OriginFedCM, KindPopup
		return
	}
	// A window.open seen moments ago, from any tab, explains the tab better
	// than timing does.
	if wo := t.openForLocked(rec); wo != nil {
		rec.opener, rec.origin = wo.tab, OriginPage
		t.matchOpenLocked(rec, wo)
		return
	}
	if info.OpenerID != "" {
		// Opened by a page we do not track (or no longer): never guess.
		rec.origin = OriginPage
		return
	}
	if rec.holdAgent {
		return
	}
	if li := t.lastInput; li.tab != "" && now.Sub(li.at) <= t.o.GestureWindow && t.liveLocked(li.tab) != nil && li.tab != rec.id {
		rec.opener, rec.origin, rec.heuristic = li.tab, OriginPage, true
	}
}

// openForLocked returns the unmatched window.open, of any tab, that best
// explains rec: one for rec's URL, else the newest, within BlockedAfter.
func (t *Tracker) openForLocked(rec *tabRec) *windowOpen {
	var byURL, newest *windowOpen
	for _, wo := range t.opens {
		if wo.matched || rec.created.Sub(wo.at) > t.o.BlockedAfter || t.liveLocked(wo.tab) == nil || wo.tab == rec.id {
			continue
		}
		if sameURL(wo.url, rec.url) && (byURL == nil || wo.at.After(byURL.at)) {
			byURL = wo
		}
		if newest == nil || wo.at.After(newest.at) {
			newest = wo
		}
	}
	if byURL != nil || rec.holdAgent {
		return byURL // a tab the agent may be opening takes only an exact match
	}
	return newest
}

// sameURL compares URLs, ignoring a trailing slash.
func sameURL(a, b string) bool {
	return a != "" && strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

// matchOpenLocked pairs rec with wo, or with a window.open its opener made.
func (t *Tracker) matchOpenLocked(rec *tabRec, wo *windowOpen) {
	if rec.opener == "" {
		return
	}
	if wo == nil {
		for _, o := range t.opens {
			if !o.matched && o.tab == rec.opener && rec.created.Sub(o.at) <= t.o.BlockedAfter {
				wo = o
				break
			}
		}
	}
	if wo == nil {
		return
	}
	wo.matched, rec.matched, rec.openURL, rec.open = true, true, wo.url, wo
	if isPopupFeatures(wo.features) {
		rec.kind = KindPopup
	}
}

// followLocked applies the follow rules to a tab a page (or someone else)
// opened: the agent moves to a tab its active tab opened, unless the same
// action opened several (a burst, which is listed instead).
func (t *Tracker) followLocked(rec *tabRec) {
	if rec.opener == "" || !t.follow {
		return
	}
	// Other tabs this opener opened moments ago: one action, several tabs.
	var burst []*tabRec
	for _, o := range t.tabs {
		if o != rec && !o.closed && o.opener == rec.opener && o.origin != OriginAgent && rec.created.Sub(o.created) <= t.o.GestureWindow {
			burst = append(burst, o)
		}
	}
	activeInBurst := false
	for _, o := range burst {
		if o.id == t.active {
			activeInBurst = true
		}
	}
	if len(burst) > 0 && (rec.opener == t.active || activeInBurst) {
		if activeInBurst {
			// Undo the switch to the first of them.
			for _, o := range burst {
				o.followed = false
			}
			if n := len(t.stack); n > 0 && t.stack[n-1] == rec.opener {
				t.stack = t.stack[:n-1]
			}
			t.active = rec.opener
			t.tabs[rec.opener].lastActive = time.Now()
		}
		all := append(burst, rec)
		slices.SortFunc(all, func(a, b *tabRec) int { return a.created.Compare(b.created) })
		rec.burst = make([]string, len(all))
		for i, o := range all {
			rec.burst[i] = o.id
		}
		return
	}
	if rec.opener != t.active {
		return
	}
	t.stack = append(t.stack, t.active)
	t.active = rec.id
	rec.followed = true
	rec.lastActive = time.Now()
}

// unfollowLocked undoes following rec (its opener turned out to be
// another tab): the agent goes back where it was.
func (t *Tracker) unfollowLocked(rec *tabRec) {
	if !rec.followed {
		return
	}
	rec.followed = false
	if t.active != rec.id {
		return
	}
	back := ""
	if n := len(t.stack); n > 0 {
		back = t.stack[n-1]
		t.stack = t.stack[:n-1]
	}
	if back == "" || t.liveLocked(back) == nil {
		back = t.mruLocked(rec.id)
	}
	t.active = back
	if r := t.tabs[back]; r != nil {
		r.lastActive = time.Now()
	}
}

// openedNoticeLocked is the tab.opened notice for rec as it stands.
func (t *Tracker) openedNoticeLocked(rec *tabRec) Notice {
	u := rec.url
	if rec.openURL != "" {
		u = rec.openURL
	}
	data := map[string]any{"tab": rec.id, "kind": rec.kind, "origin": rec.origin, "url": u, "followed": rec.followed, "reason": t.reasonOf(rec)}
	if rec.opener != "" {
		data["opener"] = rec.opener
	} else {
		data["opener"] = nil
	}
	if rec.heuristic {
		data["opener_inferred"] = true
	}
	st := t.o.Known.Now() // read before the addresses are judged
	if len(rec.burst) > 0 {
		bt := make([]burstTab, 0, len(rec.burst))
		for _, id := range rec.burst {
			if o := t.tabs[id]; o != nil {
				bu := o.url
				if o.openURL != "" {
					bu = o.openURL
				}
				bt = append(bt, burstTab{o.id, t.o.MaskAt(o.id, bu, nil, bu)}) // masked whole before a notice shortens it
			}
		}
		data["burst"] = slices.Clone(rec.burst)
		return Notice{Type: EventTabOpened, Tab: rec.id, Text: textBurst(rec.opener, bt), Data: data, stamp: st}
	}
	return Notice{Type: EventTabOpened, Tab: rec.id, Text: textTabOpened(rec.id, rec.opener, rec.kind, rec.origin, t.o.MaskAt(rec.id, u, nil, u), rec.followed), Data: data, stamp: st}
}

func (t *Tracker) reasonOf(rec *tabRec) string {
	switch {
	case rec.origin == OriginAgent:
		return "agent"
	case rec.origin == OriginFedCM:
		return "fedcm_login"
	case rec.opener == "":
		return "user"
	case rec.kind == KindPopup:
		return "popup"
	}
	return "new_tab"
}

// closeLocked marks rec closed, moves the agent if rec was its tab, and
// returns the notices to emit now (a return to an opener is reported once
// the opener settled). The caller removes the folders closedDirsLocked
// collects.
func (t *Tracker) closeLocked(rec *tabRec, by string) []Notice {
	if rec.closed {
		return nil
	}
	out := t.releaseLocked(rec, true)
	rec.closed = true
	if t.agentClosing[rec.target] {
		by = "agent"
		delete(t.agentClosing, rec.target)
	}
	rec.closedBy = by
	t.stack = slices.DeleteFunc(t.stack, func(s string) bool { return s == rec.id })
	t.dropDialogsLocked(rec.id)
	if dirs := t.dropSnapshotsLocked(rec.id); len(dirs) > 0 {
		t.goLocked(func() { removeAll(dirs) })
	}
	for f, n := range t.frames {
		if n.owner == rec.target {
			delete(t.frames, f)
		}
	}
	data := map[string]any{"tab": rec.id, "by": by}
	if len(rec.downloads) > 0 {
		data["downloads"] = slices.Clone(rec.downloads)
	}
	if t.active != rec.id {
		return append(out, Notice{Type: EventTabClosed, Tab: rec.id, Text: textTabClosed(rec.id, by, "", ""), Data: data})
	}
	ret, reason := "", "popup_closed"
	for len(t.stack) > 0 {
		top := t.stack[len(t.stack)-1]
		t.stack = t.stack[:len(t.stack)-1]
		if t.liveLocked(top) != nil {
			ret = top
			break
		}
	}
	if ret == "" {
		ret, reason = t.mruLocked(rec.id), "tab_closed"
	}
	t.active = ret
	if ret == "" {
		// The last tab closed: the session always keeps one, unless it is
		// shutting down.
		if !t.shuttingDownLocked() {
			t.goLocked(func() {
				ctx, cancel := t.callCtx()
				defer cancel()
				if _, err := t.Open(ctx, "", false); err != nil && !t.shuttingDown() {
					t.log.Warn("tabs: could not open a blank tab after the last one closed", "err", err)
				}
			})
		}
		return append(out, Notice{Type: EventTabClosed, Tab: rec.id, Text: textTabClosed(rec.id, by, "", ""), Data: data})
	}
	r := t.tabs[ret]
	r.lastActive = time.Now()
	nav0 := r.navSeq
	closedAt := time.Now()
	started := t.goLocked(func() {
		defer t.locked(func() {
			t.returning--
			t.notifyLocked()
		})
		t.awaitSettled(ret, nav0, closedAt)
		u := lockedGet(t, func() string { return t.urlLocked(r) })
		data["returned_to"] = ret
		data["opener_url"] = u
		data["reason"] = reason
		st := t.o.Known.Now() // read before the address is judged
		t.emit(Notice{Type: EventTabClosed, Tab: rec.id, Text: textTabClosed(rec.id, by, ret, t.o.MaskAt(ret, u, nil, u)), Data: data, stamp: st})
	})
	if started {
		t.returning++
	}
	return out
}

// awaitSettled waits for a navigation of tab that starts within the settle
// window after since (or is already running), and for it to finish, at
// most ReturnWait in all.
func (t *Tracker) awaitSettled(tab string, nav0 uint64, since time.Time) {
	r := func() *tabRec { return t.tabs[tab] }
	moving := t.waitUntil(t.ctx, since.Add(t.o.SettleWindow), func() bool {
		x := r()
		return x == nil || x.closed || x.loading || x.navSeq > nav0
	})
	if !moving {
		return
	}
	t.waitUntil(t.ctx, since.Add(t.o.ReturnWait), func() bool {
		x := r()
		return x == nil || x.closed || !x.loading
	})
}

// dropDialogsLocked forgets the pending dialogs of a closed tab.
func (t *Tracker) dropDialogsLocked(tab string) {
	for id, p := range t.pending {
		if p.Tab == tab {
			if p.timer != nil {
				p.timer.Stop()
			}
			delete(t.pending, id)
		}
	}
	delete(t.chooserWaiters, tab)
	delete(t.fedcmLogin, tab)
}

// onDestroyed handles the end of a page target.
func (t *Tracker) onDestroyed(id target.ID, by string) {
	var rms []func()
	var out []Notice
	t.locked(func() { rms, out = t.destroyedLocked(id, by) })
	for _, rm := range rms {
		rm() // the session is gone; this only drops our references
	}
	t.publishAll(out)
}

// destroyedLocked is onDestroyed's locked part: it returns the target's
// handler removers and the notices to publish.
func (t *Tracker) destroyedLocked(id target.ID, by string) (rms []func(), out []Notice) {
	delete(t.prerender, id)
	delete(t.preOwner, id)
	delete(t.frameParent, cdproto.FrameID(id))
	rms = t.removers[id]
	delete(t.removers, id)
	delete(t.watched, id)
	delete(t.setUp, id)
	rec := t.byTarget[id]
	if rec == nil {
		for f, n := range t.frames {
			if n.owner == id {
				delete(t.frames, f)
			}
		}
		if !t.closed {
			t.destroyed[id] = true
			if len(t.destroyed) > 1024 {
				clear(t.destroyed)
			}
		}
		return rms, nil
	}
	t.faultPoint("destroyed")
	out = t.closeLocked(rec, by)
	t.recordLocked(out)
	return rms, out
}

// TakeNotices returns the notices since the last call, compacted: a tab
// that opened and closed again in between is one notice, and tabs that a
// later burst notice lists are not reported one by one. The full record
// stays available through NoticesSince and the event bus.
func (t *Tracker) TakeNotices() []Notice {
	var batch []Notice
	t.locked(func() {
		for _, n := range t.notices {
			if n.Seq > t.taken {
				t.taken = n.Seq
				// A notice from before the service learned a value is no longer shown,
				// whatever it tells (Options.Known).
				if t.o.Known.Fresh(n.stamp) {
					batch = append(batch, n)
				}
			}
		}
	})
	return compactMasked(batch, t.o.Mask)
}

// NoticesSince returns the retained notices after seq, uncompacted.
func (t *Tracker) NoticesSince(seq uint64) []Notice {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Notice
	for _, n := range t.notices {
		if n.Seq > seq && t.o.Known.Fresh(n.stamp) {
			out = append(out, n)
		}
	}
	return out
}

// compact merges notices about the same short-lived tab.
func compact(batch []Notice) []Notice {
	return compactMasked(batch, func(s string) string { return s })
}

// compactMasked is compact with the masker the URLs of merged notices go through before a
// notice shortens them.
func compactMasked(batch []Notice, mask func(string) string) []Notice {
	if len(batch) < 2 {
		return batch
	}
	drop := map[int]bool{}
	inBurst := map[string]int{} // tab → index of the burst notice listing it
	for i, n := range batch {
		if ids, ok := n.Data["burst"].([]string); ok {
			for _, id := range ids {
				inBurst[id] = i
			}
		}
	}
	for i, n := range batch {
		if n.Type == EventTabOpened {
			if j, ok := inBurst[n.Tab]; ok && j > i {
				drop[i] = true
			}
		}
	}
	for i, n := range batch {
		if n.Type != EventTabOpened || drop[i] {
			continue
		}
		if _, isBurst := n.Data["burst"]; isBurst {
			continue
		}
		for j := i + 1; j < len(batch); j++ {
			c := batch[j]
			if c.Type != EventTabClosed || c.Tab != n.Tab {
				continue
			}
			data := map[string]any{}
			for k, v := range n.Data {
				data[k] = v
			}
			for k, v := range c.Data {
				data[k] = v
			}
			data["opened_and_closed"] = true
			opener, _ := n.Data["opener"].(string)
			u, _ := n.Data["url"].(string)
			ret, _ := c.Data["returned_to"].(string)
			ou, _ := c.Data["opener_url"].(string)
			var dls []string
			if d, ok := c.Data["downloads"].([]string); ok {
				dls = d
			}
			text := textTabOpenedClosed(n.Tab, opener, mask(u), ret, mask(ou), dls)
			if by, _ := c.Data["by"].(string); by != "page" {
				text = textTabClosed(n.Tab, by, ret, mask(ou))
			}
			batch[j] = Notice{Seq: c.Seq, Type: EventTabClosed, Tab: c.Tab, Text: text, Data: data}
			drop[i] = true
			break
		}
	}
	out := make([]Notice, 0, len(batch))
	for i, n := range batch {
		if !drop[i] {
			out = append(out, n)
		}
	}
	return out
}
