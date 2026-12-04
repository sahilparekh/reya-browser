// Package targets attaches to every page, frame and worker of a browser
// before it runs any script, and keeps a registry of them.
//
// Manager.Start turns on target discovery and auto-attach on the browser
// session, with waitForDebuggerOnStart and flat sessions. Every attached
// target then goes through an init pipeline before it may run:
//
//   - OnAttach callbacks run synchronously while the new session's first
//     events are still held, so a callback can register its own event
//     handlers without missing any.
//   - Hooks run in priority order with one shared deadline (InitTimeout).
//     The core hook (PriorityCore) turns on auto-attach for the target's own
//     children (cross-site frames and dedicated workers attach only per
//     session), page events, lifecycle events and inspector events. Other
//     packages add their hooks: stealth at PriorityStealth, network capture at
//     PriorityNetwork, tabs at PriorityTabs.
//   - Runtime.runIfWaitingForDebugger always runs last, even when a hook
//     failed or the deadline passed, so no target stays paused. A failure is
//     reported as a target.init_failed event.
//
// The registry follows Target.targetCreated, targetInfoChanged,
// targetDestroyed and the crash events, and answers Check with TAB_CRASHED
// for a target whose renderer crashed.
package targets

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/inspector"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
)

// Hook priorities. Lower runs first.
const (
	PriorityCore    = 0
	PriorityStealth = 10
	PriorityNetwork = 20
	PriorityTabs    = 30
)

// DefaultInitTimeout bounds the whole init pipeline of one target.
const DefaultInitTimeout = 5 * time.Second

// resumeTimeout bounds Runtime.runIfWaitingForDebugger itself.
const resumeTimeout = 5 * time.Second

// closeTimeout bounds each call Close makes.
const closeTimeout = 2 * time.Second

// Event types emitted through Options.Emit. The event bus publishes them
// under the same names.
const (
	// EventAttached: a target was attached. Data: target_id, type, url,
	// opener (target id, if any), parent_frame (frame id, if any).
	EventAttached = "target.attached"
	// EventDetached: a target's session ended. Data: target_id, type.
	EventDetached = "target.detached"
	// EventCrashed: a target's renderer crashed. Data: target_id, and status
	// and error_code when the browser reported them.
	EventCrashed = "target.crashed"
	// EventInitFailed: an init hook failed or the init deadline passed. The
	// target was resumed anyway. Data: target_id, type, hook, error.
	EventInitFailed = "target.init_failed"
)

// Event is something the manager reports to its owner.
type Event struct {
	Type      string
	TargetID  target.ID
	SessionID target.SessionID
	Data      map[string]any
}

// Hook is one step of the init pipeline.
type Hook struct {
	// Name identifies the hook in events and logs.
	Name string
	// Priority orders hooks; lower runs first. Hooks of equal priority run
	// in the order they were added.
	Priority int
	// Types lists the target types the hook applies to ("page", "iframe",
	// "worker", "service_worker", "shared_worker", …, or "*" for all). Empty
	// means page and iframe targets.
	Types []string
	// Run prepares the target. ctx carries the pipeline's shared deadline;
	// a hook that outlives it is abandoned (the target is resumed without
	// waiting for it). Run must not wait for events of its own target that
	// only arrive after the target runs.
	Run func(ctx context.Context, t *Target) error
}

func (h *Hook) appliesTo(typ string) bool {
	if len(h.Types) == 0 {
		return typ == "page" || typ == "iframe"
	}
	return slices.Contains(h.Types, "*") || slices.Contains(h.Types, typ)
}

// Options configures a Manager.
type Options struct {
	// InitTimeout bounds the init pipeline of each target. Zero means
	// DefaultInitTimeout.
	InitTimeout time.Duration
	// OnAttach is called for every attached target, synchronously, before
	// any of the target's events are delivered. It runs on a CDP dispatcher
	// goroutine: it must return quickly and must not make calls on the
	// target (hooks are for that). It may register event handlers on
	// t.Session().
	OnAttach func(t *Target)
	// Emit receives the manager's events, in order per target. It is called
	// on CDP dispatcher goroutines and must not block.
	Emit func(Event)
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Info is a snapshot of one known target.
type Info struct {
	TargetID      target.ID                `json:"target_id"`
	Type          string                   `json:"type"`
	Subtype       string                   `json:"subtype,omitempty"`
	URL           string                   `json:"url"`
	Title         string                   `json:"title"`
	OpenerID      target.ID                `json:"opener,omitempty"`
	ParentFrameID cdproto.FrameID          `json:"parent_frame,omitempty"`
	SessionID     target.SessionID         `json:"session_id,omitempty"`
	Attached      bool                     `json:"attached"`
	Crashed       bool                     `json:"crashed,omitempty"`
	ParentSession target.SessionID         `json:"parent_session,omitempty"`
	BrowserCtx    cdproto.BrowserContextID `json:"browser_context,omitempty"`
}

// Target is an attached target, as hooks and OnAttach see it.
type Target struct {
	m       *Manager
	id      target.ID
	typ     string
	session *cdp.Session
	waiting bool
	ready   chan struct{}

	removers []func() // the manager's handlers on session; guarded by m.mu
}

// ID returns the target id.
func (t *Target) ID() target.ID { return t.id }

// Type returns the target type ("page", "iframe", "worker", …).
func (t *Target) Type() string { return t.typ }

// Session returns the target's flat CDP session.
func (t *Target) Session() *cdp.Session { return t.session }

// WaitingForDebugger reports whether the target was paused when it attached.
func (t *Target) WaitingForDebugger() bool { return t.waiting }

// Info returns the target's current registry entry.
func (t *Target) Info() Info {
	i, _ := t.m.Get(t.id)
	return i
}

// Ready is closed once the init pipeline has finished and the target was
// told to run.
func (t *Target) Ready() <-chan struct{} { return t.ready }

type record struct {
	info       target.Info
	order      uint64
	t          *Target // nil while not attached
	parent     target.SessionID
	crashed    bool
	discovered bool // reported by targetCreated and not yet destroyed
}

// Manager tracks and initializes the targets of one browser connection.
type Manager struct {
	conn *cdp.Conn
	opts Options
	log  *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	hmu   sync.RWMutex
	hooks []Hook

	mu        sync.Mutex
	targets   map[target.ID]*record
	bySession map[target.SessionID]*Target
	seq       uint64
	changed   chan struct{}
	started   bool
	closed    bool
	removers  []func()

	wg sync.WaitGroup
}

// New returns a manager for conn with the core hook installed. Call AddHook
// for more hooks, then Start.
func New(conn *cdp.Conn, opts Options) *Manager {
	if opts.InitTimeout <= 0 {
		opts.InitTimeout = DefaultInitTimeout
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		conn: conn, opts: opts, log: log, ctx: ctx, cancel: cancel,
		targets: map[target.ID]*record{}, bySession: map[target.SessionID]*Target{},
		changed: make(chan struct{}),
	}
	m.hooks = []Hook{{Name: "core", Priority: PriorityCore, Run: coreHook}}
	go func() {
		select {
		case <-conn.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return m
}

// AddHook adds an init hook. It applies to targets attached from then on.
func (m *Manager) AddHook(h Hook) {
	if h.Run == nil {
		return
	}
	m.hmu.Lock()
	defer m.hmu.Unlock()
	m.hooks = append(m.hooks, h)
	sort.SliceStable(m.hooks, func(i, j int) bool { return m.hooks[i].Priority < m.hooks[j].Priority })
}

func (m *Manager) hooksFor(typ string) []Hook {
	m.hmu.RLock()
	defer m.hmu.RUnlock()
	var out []Hook
	for _, h := range m.hooks {
		if h.appliesTo(typ) {
			out = append(out, h)
		}
	}
	return out
}

// Start turns on target discovery and auto-attach on the browser session.
// Targets that already exist are attached at once (they are not paused).
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	m.mu.Unlock()

	b := m.conn.Browser()
	for _, r := range m.watchSession(b) {
		m.track(r)
	}
	m.track(b.OnEvent(target.TargetCreated.Method, func(ev cdp.Event) { m.onInfo(ev, true) }))
	m.track(b.OnEvent(target.TargetInfoChanged.Method, func(ev cdp.Event) { m.onInfo(ev, false) }))
	m.track(b.OnEvent(target.TargetDestroyed.Method, m.onDestroyed))
	m.track(b.OnEvent(target.TargetCrashed.Method, m.onTargetCrashed))

	if _, err := cdproto.Call(ctx, b, target.SetDiscoverTargets, target.SetDiscoverTargetsParams{Discover: true}); err != nil {
		return err
	}
	return setAutoAttach(ctx, b)
}

func setAutoAttach(ctx context.Context, s *cdp.Session) error {
	flatten := true
	_, err := cdproto.Call(ctx, s, target.SetAutoAttach, target.SetAutoAttachParams{
		AutoAttach: true, WaitForDebuggerOnStart: true, Flatten: &flatten,
	})
	return err
}

func (m *Manager) track(remove func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removers = append(m.removers, remove)
}

// watchSession installs the handlers for targets attached through s.
func (m *Manager) watchSession(s *cdp.Session) []func() {
	return []func(){
		s.OnEvent(target.AttachedToTarget.Method, func(ev cdp.Event) { m.onAttached(s, ev) }),
		s.OnEvent(target.DetachedFromTarget.Method, m.onDetached),
	}
}

// Close stops tracking. It turns auto-attach off (on the browser session
// and on every attached page and frame), stops running init pipelines after
// their current hook, resumes the targets they were preparing, and waits for
// them. Nothing is left paused if the browser lives on. The registry stays
// readable.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	var sessions []*cdp.Session
	if m.started {
		sessions = append(sessions, m.conn.Browser())
	}
	for _, t := range m.bySession {
		if t.typ == "page" || t.typ == "iframe" {
			sessions = append(sessions, t.session)
		}
	}
	m.mu.Unlock()
	m.cancel()

	// Turn auto-attach off while the attach handlers are still installed,
	// so a target attached in the meantime is still resumed.
	var wg sync.WaitGroup
	for _, s := range sessions {
		if sessionEnded(s) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
			defer cancel()
			flatten := true // the policy only lets flat-session auto-attach calls through
			_, _ = cdproto.Call(ctx, s, target.SetAutoAttach, target.SetAutoAttachParams{AutoAttach: false, Flatten: &flatten})
		}()
	}
	wg.Wait()

	m.mu.Lock()
	removers := m.removers
	m.removers = nil
	for _, t := range m.bySession {
		removers = append(removers, t.removers...)
		t.removers = nil
	}
	m.mu.Unlock()
	for _, r := range removers {
		r()
	}
	m.wg.Wait()
}

func decode[T any](ev cdp.Event) (T, bool) {
	var v T
	err := jsonv2.Unmarshal(ev.Params, &v, jsonv2.AllowInvalidUTF8(true))
	return v, err == nil
}

// recordLocked returns the record for id, creating it.
func (m *Manager) recordLocked(id target.ID) *record {
	r := m.targets[id]
	if r == nil {
		m.seq++
		r = &record{order: m.seq}
		m.targets[id] = r
	}
	return r
}

func (m *Manager) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (m *Manager) onInfo(ev cdp.Event, created bool) {
	p, ok := decode[struct {
		TargetInfo *target.Info `json:"targetInfo"`
	}](ev)
	if !ok || p.TargetInfo == nil || p.TargetInfo.TargetID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recordLocked(p.TargetInfo.TargetID)
	r.info = *p.TargetInfo
	if created {
		r.discovered = true
	}
	m.notifyLocked()
}

func (m *Manager) onDestroyed(ev cdp.Event) {
	p, ok := decode[target.EventTargetDestroyed](ev)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.targets[p.TargetID]; r != nil {
		r.discovered = false
		if r.t == nil {
			delete(m.targets, p.TargetID)
		}
		m.notifyLocked()
	}
}

func (m *Manager) onAttached(parent *cdp.Session, ev cdp.Event) {
	p, ok := decode[target.EventAttachedToTarget](ev)
	if !ok || p.TargetInfo == nil || p.SessionID == "" {
		return
	}
	s := m.conn.Session(p.SessionID)
	if s == nil {
		return // detached again before its attach was delivered
	}
	t := &Target{m: m, id: p.TargetInfo.TargetID, typ: p.TargetInfo.Type, session: s,
		waiting: p.WaitingForDebugger, ready: make(chan struct{})}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		// Attached while Close turns auto-attach off: resume it untracked.
		if p.WaitingForDebugger {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), resumeTimeout)
				defer cancel()
				_, _ = cdproto.Call(ctx, s, runtime.RunIfWaitingForDebugger, cdproto.Empty{})
			}()
		}
		return
	}
	r := m.recordLocked(t.id)
	r.info = *p.TargetInfo
	r.t = t
	r.parent = parent.ID()
	r.crashed = false
	m.bySession[p.SessionID] = t
	m.notifyLocked()
	m.wg.Add(1)
	m.mu.Unlock()

	// Handlers for the new session go in before its first event is
	// delivered (the connection holds them until this handler returns).
	removers := append(m.watchSession(s),
		s.OnEvent(inspector.TargetCrashed.Method, func(cdp.Event) { m.markCrashed(t.id, nil) }),
		s.OnEvent(inspector.TargetReloadedAfterCrash.Method, func(cdp.Event) { m.clearCrashed(t.id) }),
		s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
			if p, ok := decode[page.EventFrameNavigated](ev); ok && p.Frame != nil && p.Frame.ParentID == "" {
				m.clearCrashed(t.id)
			}
		}))
	m.mu.Lock()
	t.removers = removers
	m.mu.Unlock()
	if m.opts.OnAttach != nil {
		m.safely("OnAttach", func() { m.opts.OnAttach(t) })
	}

	data := map[string]any{"target_id": t.id, "type": t.typ, "url": p.TargetInfo.URL}
	if p.TargetInfo.OpenerID != "" {
		data["opener"] = p.TargetInfo.OpenerID
	}
	if p.TargetInfo.ParentFrameID != "" {
		data["parent_frame"] = p.TargetInfo.ParentFrameID
	}
	m.emit(Event{Type: EventAttached, TargetID: t.id, SessionID: p.SessionID, Data: data})
	go m.initTarget(t)
}

func (m *Manager) onDetached(ev cdp.Event) {
	p, ok := decode[target.EventDetachedFromTarget](ev)
	if !ok {
		return
	}
	m.mu.Lock()
	t := m.bySession[p.SessionID]
	if t == nil {
		m.mu.Unlock()
		return
	}
	delete(m.bySession, p.SessionID)
	t.removers = nil // the session's handlers end with it
	if r := m.targets[t.id]; r != nil && r.t == t {
		r.t = nil
		if !r.discovered {
			delete(m.targets, t.id)
		}
	}
	m.notifyLocked()
	m.mu.Unlock()
	m.emit(Event{Type: EventDetached, TargetID: t.id, SessionID: p.SessionID,
		Data: map[string]any{"target_id": t.id, "type": t.typ}})
}

func (m *Manager) onTargetCrashed(ev cdp.Event) {
	p, ok := decode[target.EventTargetCrashed](ev)
	if !ok {
		return
	}
	m.markCrashed(p.TargetID, map[string]any{"status": p.Status, "error_code": p.ErrorCode})
}

func (m *Manager) markCrashed(id target.ID, extra map[string]any) {
	m.mu.Lock()
	r := m.targets[id]
	if r == nil || r.crashed {
		m.mu.Unlock()
		return
	}
	r.crashed = true
	var sid target.SessionID
	if r.t != nil {
		sid = r.t.session.ID()
	}
	m.notifyLocked()
	m.mu.Unlock()
	data := map[string]any{"target_id": id}
	for k, v := range extra {
		data[k] = v
	}
	m.emit(Event{Type: EventCrashed, TargetID: id, SessionID: sid, Data: data})
}

func (m *Manager) clearCrashed(id target.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.targets[id]; r != nil && r.crashed {
		r.crashed = false
		m.notifyLocked()
	}
}

// initTarget runs the hooks for t under one deadline, then resumes it.
// Whether to resume depends only on whether t's own session is still there:
// a hook's error (even one about some other session) never leaves a live
// target paused. Close stops the remaining hooks but still resumes.
func (m *Manager) initTarget(t *Target) {
	defer m.wg.Done()
	defer close(t.ready)
	ctx, cancel := context.WithTimeout(m.ctx, m.opts.InitTimeout)
	defer cancel()
	for _, h := range m.hooksFor(t.typ) {
		if m.ctx.Err() != nil || sessionEnded(t.session) {
			break
		}
		err := m.runHook(ctx, h, t)
		if err == nil {
			continue
		}
		if sessionEnded(t.session) {
			return // nothing left to resume
		}
		if m.ctx.Err() == nil {
			m.initFailed(t, h.Name, err)
		}
		if ctx.Err() != nil {
			break // the shared deadline passed (or Close): skip the remaining hooks
		}
	}
	if sessionEnded(t.session) {
		return
	}
	// Not bound to m.ctx: a target must be resumed even while the manager
	// closes.
	rctx, rcancel := context.WithTimeout(context.Background(), resumeTimeout)
	defer rcancel()
	if _, err := cdproto.Call(rctx, t.session, runtime.RunIfWaitingForDebugger, cdproto.Empty{}); err != nil {
		if !sessionEnded(t.session) && m.ctx.Err() == nil {
			m.initFailed(t, "resume", err)
		}
	}
}

// sessionEnded reports whether s (or its whole connection) is gone.
func sessionEnded(s *cdp.Session) bool {
	select {
	case <-s.Done():
		return true
	case <-s.Conn().Done():
		return true
	default:
		return false
	}
}

// runHook runs one hook, but stops waiting for it when ctx ends.
func (m *Manager) runHook(ctx context.Context, h Hook, t *Target) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("init deadline passed before the hook ran: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				m.log.Error("target init hook panicked", "hook", h.Name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
				done <- fmt.Errorf("hook panicked: %v", r)
			}
		}()
		done <- h.Run(ctx, t)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("init deadline passed while the hook ran: %w", ctx.Err())
	}
}

func (m *Manager) initFailed(t *Target, hook string, err error) {
	m.log.Warn("target init step failed; the target is resumed anyway", "target", t.id, "type", t.typ, "hook", hook, "err", err)
	m.emit(Event{Type: EventInitFailed, TargetID: t.id, SessionID: t.session.ID(), Data: map[string]any{
		"target_id": t.id, "type": t.typ, "hook": hook, "error": err.Error(),
	}})
}

// coreHook prepares a page or frame: auto-attach for its own children
// (paused at start like everything else), page and lifecycle events, and
// inspector events (renderer crashes).
func coreHook(ctx context.Context, t *Target) error {
	s := t.session
	if err := setAutoAttach(ctx, s); err != nil {
		return err
	}
	if _, err := cdproto.Call(ctx, s, page.Enable, page.EnableParams{}); err != nil {
		return err
	}
	if _, err := cdproto.Call(ctx, s, page.SetLifecycleEventsEnabled, page.SetLifecycleEventsEnabledParams{Enabled: true}); err != nil {
		return err
	}
	_, err := cdproto.Call(ctx, s, inspector.Enable, cdproto.Empty{})
	return err
}

func (m *Manager) emit(e Event) {
	if m.opts.Emit != nil {
		m.safely("Emit", func() { m.opts.Emit(e) })
	}
}

func (m *Manager) safely(what string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			m.log.Error("targets callback panicked", "callback", what, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
	}()
	fn()
}

func (m *Manager) infoLocked(id target.ID, r *record) Info {
	i := Info{
		TargetID: id, Type: r.info.Type, Subtype: r.info.Subtype, URL: r.info.URL, Title: r.info.Title,
		OpenerID: r.info.OpenerID, ParentFrameID: r.info.ParentFrameID, Crashed: r.crashed,
		BrowserCtx: r.info.BrowserContextID,
	}
	if r.t != nil {
		i.Attached, i.SessionID, i.ParentSession = true, r.t.session.ID(), r.parent
		if i.Type == "" {
			i.Type = r.t.typ
		}
	}
	return i
}

// Get returns the registry entry for id.
func (m *Manager) Get(id target.ID) (Info, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.targets[id]
	if r == nil {
		return Info{}, false
	}
	return m.infoLocked(id, r), true
}

// Targets returns every known target, oldest first.
func (m *Manager) Targets() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	type entry struct {
		order uint64
		info  Info
	}
	es := make([]entry, 0, len(m.targets))
	for id, r := range m.targets {
		es = append(es, entry{r.order, m.infoLocked(id, r)})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].order < es[j].order })
	out := make([]Info, len(es))
	for i, e := range es {
		out[i] = e.info
	}
	return out
}

// Pages returns the known top-level pages, oldest first.
func (m *Manager) Pages() []Info {
	return slices.DeleteFunc(m.Targets(), func(i Info) bool { return i.Type != "page" })
}

// Target returns the attached target with id, or nil.
func (m *Manager) Target(id target.ID) *Target {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.targets[id]; r != nil {
		return r.t
	}
	return nil
}

// BySession returns the attached target with session id sid, or nil.
func (m *Manager) BySession(sid target.SessionID) *Target {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bySession[sid]
}

// WaitFor waits until a target satisfying match is known, and returns it.
func (m *Manager) WaitFor(ctx context.Context, match func(Info) bool) (Info, error) {
	for {
		m.mu.Lock()
		ch := m.changed
		var found *Info
		ids := make([]target.ID, 0, len(m.targets))
		for id := range m.targets {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return m.targets[ids[i]].order < m.targets[ids[j]].order })
		for _, id := range ids {
			if i := m.infoLocked(id, m.targets[id]); match(i) {
				found = &i
				break
			}
		}
		m.mu.Unlock()
		if found != nil {
			return *found, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return Info{}, ctx.Err()
		case <-m.ctx.Done():
			return Info{}, cdpGone(m.conn)
		}
	}
}

func cdpGone(c *cdp.Conn) error {
	if err := c.Err(); err != nil {
		return err
	}
	return action.New(cdp.CodeDisconnected, "the target registry is closed", "Start a new session.")
}

// Check returns nil when target id is attached and its renderer is alive,
// an error with CodeTabCrashed when it crashed, and one with CodeTabClosed
// when it is gone.
func (m *Manager) Check(id target.ID) error {
	m.mu.Lock()
	r := m.targets[id]
	var crashed, attached bool
	if r != nil {
		crashed, attached = r.crashed, r.t != nil
	}
	m.mu.Unlock()
	switch {
	case crashed:
		return action.New(CodeTabCrashed, "the tab's renderer crashed",
			"Call open with a URL to load the tab again, or close it with tabs(action=close).")
	case !attached:
		return action.New(CodeTabClosed, "the tab is closed", "List the tabs and pick another one.")
	}
	return nil
}

// OpenOptions configures Open.
type OpenOptions struct {
	// Background opens the tab without focusing it.
	Background bool
	// BrowserContextID creates the tab in that browser context.
	BrowserContextID cdproto.BrowserContextID
}

// Open creates a tab, waits until its init hooks ran, and only then starts
// loading url (unless it is empty or about:blank).
//
// A tab must be created blank: Target.createTarget with a URL starts that
// navigation in a renderer that is not paused, so the document can load and
// run scripts before any hook ran. A blank tab is paused at start like a
// popup, and the navigation that follows happens with every hook in place.
func (m *Manager) Open(ctx context.Context, url string, o OpenOptions) (*Target, error) {
	p := target.CreateTargetParams{URL: "about:blank", BrowserContextID: o.BrowserContextID}
	if o.Background {
		no := false
		p.Focus = &no
	}
	res, err := cdproto.Call(ctx, m.conn.Browser(), target.CreateTarget, p)
	if err != nil {
		return nil, err
	}
	if _, err := m.WaitFor(ctx, func(i Info) bool { return i.TargetID == res.TargetID && i.Attached }); err != nil {
		return nil, err
	}
	t := m.Target(res.TargetID)
	if t == nil {
		return nil, action.New(CodeTabClosed, "the new tab closed while it was being prepared", "Open the tab again.")
	}
	select {
	case <-t.Ready():
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if url == "" || url == "about:blank" {
		return t, nil
	}
	nav, err := cdproto.Call(ctx, t.session, page.Navigate, page.NavigateParams{URL: url})
	if err != nil {
		return t, err
	}
	if nav.ErrorText != "" {
		return t, action.New(CodeNavigationFailed, fmt.Sprintf("could not load %s: %s", url, nav.ErrorText),
			"Check the URL and that the site is reachable from this machine.")
	}
	return t, nil
}
