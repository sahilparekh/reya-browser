package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/domrec"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// DOM recording (record.visual dom or both, or the operator's choice for one session): each tab's
// page is recorded as rrweb events from our isolated world (package domrec) and stored beside the
// action log (record.Store.AppendDOM). Agents have no say in it and never see it.
//
// Batches arrive on the browser connection's event dispatcher; they are handed over to one writer
// per session through a queue bounded in batches and in bytes (a full queue drops the batch,
// which the store marks), so a busy page can neither slow the session's other events nor grow
// memory. A private pause stops the recorders and marks a gap. Its start is acted on at once, in
// the session's own pause transition (Session.OnPrivate): the epoch moves on and the store waits
// for fresh snapshots before the pause is visible to anyone, so nothing captured from then on is
// kept, whenever it arrives; the browser's part (stopping the recorders) follows on the watcher.
// Its end restarts the recorders with a new epoch. Pauses that are not private change nothing.
// The events about the DOM recording are the operator's: agents' readers never see them.

// PriorityDOM is the DOM recorder's place among a target's start-up hooks: after the persona,
// capture and tabs, so a recorded page looks like any other until our world runs.
const PriorityDOM = targets.PriorityTabs + 10

const (
	domQueue        = 256
	domQueueBytes   = 32 << 20
	domSnapEvery    = 10 * time.Second
	domRestartEvery = 5 * time.Second
	domCallTimeout  = 5 * time.Second
)

// domWant is the operator's choice for one session, kept across the session's browser restarts.
type domWant struct {
	mu  sync.Mutex
	set map[string]bool // session id -> on
}

func (w *domWant) get(id string) (on, set bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	on, set = w.set[id]
	return on, set
}

func (w *domWant) put(id string, on bool) {
	w.mu.Lock()
	if w.set == nil {
		w.set = map[string]bool{}
	}
	w.set[id] = on
	w.mu.Unlock()
}

func (w *domWant) forget(id string) {
	w.mu.Lock()
	delete(w.set, id)
	w.mu.Unlock()
}

// domSession is one session's DOM recording.
type domSession struct {
	mu        sync.Mutex
	on        bool      // recording now
	limited   bool      // reached record.dom_max_mb; stays off
	started   bool      // the writer and the pause watcher run
	suspended bool      // stopped for a private pause, from its start until the recorders resume
	privAt    time.Time // when the private pause started
	gapOpen   bool      // its gap's start is marked
	queued    int       // bytes in ch
	cur       *domBrowser
	lost      map[target.SessionID]int
	snapAt    map[target.SessionID]time.Time
	restartAt map[target.SessionID]time.Time
	ch        chan domItem
	done      chan struct{}
}

// domBrowser is the recorder of one launch of the session's browser.
type domBrowser struct {
	rec  *domrec.Recorder
	inst *supervisor.Instance
	b    *Browser
}

type domItem struct {
	db *domBrowser
	b  domrec.Batch
}

// The DOM paths read the session's private flag directly (an atomic the session sets under its
// own lock when a pause starts or ends): they run on the connection's event dispatcher and must
// not wait for the session manager.

// domWanted reports whether the session records its DOM: the operator's choice, else the setting.
func (rt *Session) domWanted() bool {
	if rt.svc.rec.st == nil {
		return false
	}
	if on, set := rt.svc.domWant.get(rt.id); set {
		return on
	}
	return rt.svc.cfg.Record.DOM()
}

// setupDOM gives a launch of the session's browser its recorder and start-up hook. The hook
// attaches the recorder to every page while the session records its DOM.
func (rt *Session) setupDOM(inst *supervisor.Instance, b *Browser) {
	if rt.svc.rec.st == nil {
		return
	}
	db := &domBrowser{inst: inst, b: b}
	rate := rt.svc.cfg.Record.DOMRateKB << 10
	rec, err := domrec.New(domrec.Options{
		Worlds:   inst.Worlds,
		Settings: domrec.DefaultSettings(rate),
		Deliver:  func(bt domrec.Batch) { rt.deliverDOM(db, bt) },
		Logger:   rt.svc.log,
	})
	if err != nil {
		rt.svc.log.Warn("DOM recording is unavailable", "err", err)
		return
	}
	db.rec = rec
	d := &rt.dom
	d.mu.Lock()
	d.cur = db
	on := !d.limited && rt.domWanted()
	if on && !d.on {
		d.on = true
		rt.startDOMLocked()
		defer rt.publishDOM(record.EventDOMStarted, map[string]any{"by": "config"})
	}
	suspended := d.suspended
	d.mu.Unlock()
	if suspended || rt.ss.PrivatelyPaused() {
		// Under a private pause nothing starts until it ends.
		rec.Hold()
		rec.Suspend(context.Background())
	}
	inst.Targets.AddHook(targets.Hook{Name: "domrec", Priority: PriorityDOM, Types: []string{"page"},
		Run: func(ctx context.Context, t *targets.Target) error {
			d.mu.Lock()
			on := d.on && d.cur == db
			d.mu.Unlock()
			if !on {
				return nil
			}
			if err := rec.Attach(ctx, t.Session()); err != nil {
				// A page is never held back by its recording.
				rt.svc.log.Debug("DOM recording could not attach to a tab", "session", rt.id, "err", err)
			}
			return nil
		}})
}

// startDOMLocked starts the session's writer and pause watcher once. d.mu is held.
func (rt *Session) startDOMLocked() {
	d := &rt.dom
	if d.started {
		return
	}
	d.started = true
	d.ch = make(chan domItem, domQueue)
	d.done = make(chan struct{})
	d.lost = map[target.SessionID]int{}
	d.snapAt = map[target.SessionID]time.Time{}
	d.restartAt = map[target.SessionID]time.Time{}
	go rt.domWriter(d.ch, d.done)
	go rt.domPauses(d.done)
}

// closeDOM stops the session's DOM recording when the session runtime closes.
func (rt *Session) closeDOM() {
	d := &rt.dom
	d.mu.Lock()
	wasOn := d.on
	d.on = false
	if d.started && d.done != nil {
		close(d.done)
		d.done = nil
	}
	d.mu.Unlock()
	if wasOn {
		rt.publishDOM(record.EventDOMStopped, map[string]any{"reason": "session_ended"})
	}
}

// deliverDOM runs on the connection's event dispatcher: it only queues.
func (rt *Session) deliverDOM(db *domBrowser, bt domrec.Batch) {
	d := &rt.dom
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.on || d.suspended || d.cur != db || d.ch == nil {
		return
	}
	if rt.ss.PrivatelyPaused() {
		return
	}
	n := len(bt.Params)
	if d.queued+n > domQueueBytes {
		d.lost[bt.Session.ID()]++
		return
	}
	select {
	case d.ch <- domItem{db, bt}:
		d.queued += n
	default:
		d.lost[bt.Session.ID()]++
	}
}

func (rt *Session) domWriter(ch <-chan domItem, done <-chan struct{}) {
	for {
		select {
		case it := <-ch:
			d := &rt.dom
			d.mu.Lock()
			d.queued -= len(it.b.Params)
			d.mu.Unlock()
			rt.writeDOM(it)
		case <-done:
			return
		}
	}
}

func (rt *Session) writeDOM(it domItem) {
	st := rt.svc.rec.st
	p, ok := it.db.rec.Decode(it.b)
	if !ok || st == nil {
		return
	}
	s := it.b.Session
	sid := s.ID()
	d := &rt.dom
	d.mu.Lock()
	if !d.on || d.suspended || d.cur != it.db {
		d.mu.Unlock()
		return
	}
	lost := d.lost[sid]
	delete(d.lost, sid)
	d.mu.Unlock()
	if rt.ss.PrivatelyPaused() {
		return
	}
	if p.Epoch != it.db.rec.Epoch() {
		// Captured before a private pause (or a quick pause and resume): never kept. A document
		// that keeps sending an old epoch is restarted.
		if rt.domEvery(d.restartAt, sid, domRestartEvery) {
			go rt.domCall(s, func(ctx context.Context) error { return it.db.rec.Restart(ctx, s) })
		}
		return
	}
	tab := rt.domTab(it.db, sid)
	res, err := st.AppendDOM(record.SessionRef{ID: rt.id, Name: rt.name, Profile: rt.profile}, record.DOMBatch{
		Tab: tab, Doc: p.Doc, At: it.b.At, Events: p.Events, Lost: lost + p.Lost, TooLarge: p.TooLarge,
	})
	if err != nil {
		return
	}
	switch {
	case p.TooLarge:
		// The page stopped recording its document; asking it for a snapshot changes nothing.
	case res == record.DOMDropped || res == record.DOMWithheld:
		// The store keeps nothing of the tab until a full snapshot; ask for one, not too often.
		if rt.domEvery(d.snapAt, sid, domSnapEvery) {
			go rt.domCall(s, func(ctx context.Context) error { return it.db.rec.Snapshot(ctx, s) })
		}
	case res == record.DOMLimited:
		rt.stopDOM("limit")
	}
}

// domEvery reports whether at least every has passed since the last time for sid, and notes now.
func (rt *Session) domEvery(m map[target.SessionID]time.Time, sid target.SessionID, every time.Duration) bool {
	d := &rt.dom
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if m == nil || now.Sub(m[sid]) < every {
		return false
	}
	m[sid] = now
	return true
}

func (rt *Session) domCall(s *cdp.Session, fn func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), domCallTimeout)
	defer cancel()
	select {
	case <-s.Done():
		return
	default:
	}
	_ = fn(ctx)
}

// domTab names the tab of a recorded page session.
func (rt *Session) domTab(db *domBrowser, sid target.SessionID) string {
	if t := db.inst.Targets.BySession(sid); t != nil {
		if tab := db.b.Tabs.TabOf(t.Info().TargetID); tab != "" {
			return tab
		}
		id := string(t.Info().TargetID)
		return "x" + id[:min(len(id), 8)]
	}
	return "x"
}

// domPauses follows the session's private pauses: the start of one is acted on at once by
// domPrivate (see OnPrivate); this marks the gap and does the browser's part.
func (rt *Session) domPauses(done <-chan struct{}) {
	ss := rt.ss
	unhook := ss.OnPrivate(rt.domPrivate)
	defer unhook()
	for {
		changed := ss.PauseChanged()
		rt.domPauseState()
		select {
		case <-changed:
		case <-done:
			return
		case <-ss.Done():
			return
		}
	}
}

// domPrivate runs in the session's pause transition, with the session's lock held, when a pause
// starts or stops hiding the page: at the start, before anyone sees the pause, the recorder's
// epoch moves on (every batch captured so far is stale) and the store waits for fresh snapshots.
// It makes no call to the browser.
func (rt *Session) domPrivate(private bool) {
	if !private {
		return // the watcher resumes the recorders
	}
	d := &rt.dom
	d.mu.Lock()
	if d.suspended {
		d.mu.Unlock()
		return
	}
	d.suspended = true
	d.privAt = time.Now()
	db := d.cur
	d.mu.Unlock()
	if db != nil && db.rec != nil {
		db.rec.Hold()
	}
	if st := rt.svc.rec.st; st != nil {
		st.ResyncDOM(rt.id)
	}
}

// domPauseState brings the recorders in line with the session's private pause.
func (rt *Session) domPauseState() {
	st := rt.svc.rec.st
	d := &rt.dom
	ctx, cancel := context.WithTimeout(context.Background(), domCallTimeout)
	defer cancel()
	if rt.ss.PrivatelyPaused() {
		rt.domPrivate(true) // the pause may have started before the hook was in place
		d.mu.Lock()
		db, at, open := d.cur, d.privAt, d.gapOpen
		d.gapOpen = true
		d.mu.Unlock()
		if !open {
			st.MarkDOM(rt.id, "", at, record.DOMTagGap, map[string]any{"state": "start", "why": "private pause"})
		}
		if db != nil && db.rec != nil {
			db.rec.Suspend(ctx)
		}
		return
	}
	d.mu.Lock()
	if !d.suspended {
		d.mu.Unlock()
		return
	}
	db, at, open := d.cur, d.privAt, d.gapOpen
	if db != nil && db.rec != nil {
		// Stale from here on: whatever was captured until the recorders resume.
		db.rec.Hold()
	}
	d.suspended, d.privAt, d.gapOpen = false, time.Time{}, false
	d.mu.Unlock()
	if !open {
		// A pause that came and went between two looks.
		st.MarkDOM(rt.id, "", at, record.DOMTagGap, map[string]any{"state": "start", "why": "private pause"})
	}
	st.MarkDOM(rt.id, "", time.Now(), record.DOMTagGap, map[string]any{"state": "end"})
	if db != nil && db.rec != nil {
		db.rec.Resume(ctx)
	}
}

// stopDOM stops the session's DOM recording (the operator, or the size limit).
func (rt *Session) stopDOM(reason string) {
	d := &rt.dom
	d.mu.Lock()
	if reason == "limit" {
		d.limited = true
	}
	wasOn, db := d.on, d.cur
	d.on = false
	d.mu.Unlock()
	if !wasOn {
		return
	}
	if db != nil && db.rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), domCallTimeout)
		for _, s := range db.rec.Sessions() {
			db.rec.Detach(ctx, s)
		}
		cancel()
	}
	rt.publishDOM(record.EventDOMStopped, map[string]any{"reason": reason})
}

// startDOM starts the session's DOM recording on every open tab (the operator).
func (rt *Session) startDOM(ctx context.Context) error {
	d := &rt.dom
	d.mu.Lock()
	if d.limited {
		d.mu.Unlock()
		return action.New(record.CodeLimit, "the session's DOM recording reached record.dom_max_mb and stays off",
			"Raise record.dom_max_mb for later sessions.")
	}
	if d.on {
		d.mu.Unlock()
		return nil
	}
	d.on = true
	rt.startDOMLocked()
	db := d.cur
	d.mu.Unlock()
	rt.publishDOM(record.EventDOMStarted, map[string]any{"by": "operator"})
	if db == nil || db.rec == nil {
		return nil // the next launch attaches
	}
	for _, info := range db.inst.Targets.Pages() {
		if t := db.inst.Targets.Target(info.TargetID); t != nil && t.Session() != nil {
			if err := db.rec.Attach(ctx, t.Session()); err != nil {
				rt.svc.log.Debug("DOM recording could not attach to a tab", "session", rt.id, "err", err)
			}
		}
	}
	return nil
}

func (rt *Session) publishDOM(typ string, data map[string]any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	rt.svc.bus.Publish(events.Event{Session: rt.id, Type: typ, Data: b, Private: true})
}

// markSecretField leaves a field a secret goes into out of the DOM recording whole. While the
// session records its DOM, a field that could not be marked is not typed into (the error stops
// the action).
func (rt *Session) markSecretField(ctx context.Context, s *cdp.Session, obj cdpruntime.RemoteObjectID) error {
	d := &rt.dom
	d.mu.Lock()
	db, on := d.cur, d.on
	d.mu.Unlock()
	if !on || db == nil || db.rec == nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.rec.Mark(cctx, s, obj); err != nil {
		rt.svc.log.Info("a secret was not typed: its field could not be left out of the DOM recording", "session", rt.id, "err", err)
		return err
	}
	return nil
}

// DOMRecording is a session's DOM recording state, for the operator.
type DOMRecording struct {
	Session   string `json:"session"`
	On        bool   `json:"on"`
	Default   bool   `json:"default"`
	Suspended bool   `json:"suspended,omitempty"`
	Limited   bool   `json:"limited,omitempty"`
	record.DOMMeta
}

// liveRuntime returns the runtime of a running session by id or name.
func (s *Service) liveRuntime(ref string) (*Session, error) {
	if s.mgr != nil {
		if ss := s.mgr.Lookup(ref); ss != nil {
			ref = ss.ID()
		}
	}
	rt := s.runtimeOf(ref)
	if rt == nil {
		return nil, action.New(record.CodeNotActive, fmt.Sprintf("session %q has no running browser", clipRef(ref)),
			"DOM recording is turned on and off for a running session; record.visual sets the default for new ones.")
	}
	return rt, nil
}

func clipRef(s string) string {
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

// DOMRecordingOf returns a running session's DOM recording state (by id or name).
func (s *Service) DOMRecordingOf(ref string) (DOMRecording, error) {
	rt, err := s.liveRuntime(ref)
	if err != nil {
		return DOMRecording{}, err
	}
	id := rt.id
	d := &rt.dom
	d.mu.Lock()
	out := DOMRecording{Session: id, On: d.on, Default: s.cfg.Record.DOM(), Suspended: d.on && d.suspended, Limited: d.limited}
	d.mu.Unlock()
	if s.rec.st != nil {
		if m, ok := s.rec.st.Find(id); ok && m.DOM != nil {
			out.DOMMeta = *m.DOM
		}
	}
	return out, nil
}

// SetDOMRecording turns a live session's DOM recording on or off (operator only). The choice
// holds for the rest of the session, across restarts of its browser.
func (s *Service) SetDOMRecording(ctx context.Context, ref string, on bool) (DOMRecording, error) {
	if s.rec.st == nil {
		return DOMRecording{}, action.New(record.CodeUnavailable, "recordings are unavailable in this process",
			"Check the data directory; the daemon log says why the recordings folder could not be used.")
	}
	rt, err := s.liveRuntime(ref)
	if err != nil {
		return DOMRecording{}, err
	}
	id := rt.id
	if on {
		if err := rt.startDOM(ctx); err != nil {
			return DOMRecording{}, err
		}
		s.domWant.put(id, true)
	} else {
		s.domWant.put(id, false)
		rt.stopDOM("operator")
	}
	return s.DOMRecordingOf(id)
}
