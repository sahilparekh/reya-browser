package cdp

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
)

// Session is one flat CDP session: the browser session (empty id) or a
// session attached to a page, frame or worker target. It implements the
// cdp.Session interface of cdproto, so the generated typed commands run
// through it: cdp.Call(ctx, s, page.Navigate, params).
//
// Events reach consumers through a per-session queue drained by the
// session's own dispatcher goroutine, in the order the browser sent them.
// Two kinds of consumer exist:
//
//   - OnEvent handlers run inline on the dispatcher, in order. They are for
//     internal state machines (targets, frames, worlds) and must be quick.
//     A handler may make calls, because replies are read by a separate
//     goroutine, but while it waits this session's events queue up.
//     A session attached through this one gets no events delivered until
//     this session's handlers have run for its Target.attachedToTarget, so
//     a handler can set up the new session without missing its first
//     events.
//   - Subscribe/Listen channels. Each has its own bounded buffer; a
//     subscriber that falls behind is dropped with ErrSubscriberLagged
//     instead of slowing anything down.
type Session struct {
	conn       *Conn
	id         target.SessionID
	targetID   target.ID
	targetType string
	parent     *Session

	// Guarded by conn.mu.
	ended  bool
	endErr error
	done   chan struct{}

	mb mailbox

	dispatcherID atomic.Uint64 // goroutine id of the dispatcher

	dropped     atomic.Uint64 // events shed from mb
	overflow    overflowSignal
	asyncStacks atomic.Bool // EnableDebugDomains raised the async stack depth

	// Consumers, guarded by cmu. Handler slices are copy-on-write so the
	// dispatcher can read one without holding the lock while it runs them.
	cmu        sync.Mutex
	handlers   map[string][]*handler
	subs       map[string]map[*Subscription]struct{}
	finished   bool
	finishErr  error
	cachedWild bool // true when handlers or subs exist for "*"
}

// Event is one CDP event as it arrived.
type Event struct {
	SessionID target.SessionID
	Method    string
	Params    jsonv2.Value

	release func() // for attachedToTarget: lets the new session's events flow
}

// AllEvents, passed as the method to OnEvent, Listen or Subscribe, receives
// every event of the session.
const AllEvents = "*"

type handler struct {
	fn      func(Event)
	removed atomic.Bool
	mu      sync.Mutex // held while fn runs
}

var _ cdp.Session = (*Session)(nil)

func newSession(c *Conn, id target.SessionID, targetID target.ID, targetType string, parent *Session) *Session {
	s := &Session{
		conn:       c,
		id:         id,
		targetID:   targetID,
		targetType: targetType,
		parent:     parent,
		done:       make(chan struct{}),
		handlers:   map[string][]*handler{},
		subs:       map[string]map[*Subscription]struct{}{},
	}
	s.mb.init()
	return s
}

// ID returns the session id; the browser session has the empty id.
func (s *Session) ID() target.SessionID { return s.id }

// TargetID returns the id of the target the session is attached to (empty for
// the browser session).
func (s *Session) TargetID() target.ID { return s.targetID }

// TargetType returns the target's type as the browser reported it: "page",
// "iframe", "worker", "service_worker", "shared_worker", … or "browser" for the
// browser session.
func (s *Session) TargetType() string { return s.targetType }

// Parent returns the session through which this one was attached (nil for
// the browser session).
func (s *Session) Parent() *Session { return s.parent }

// Conn returns the connection the session belongs to.
func (s *Session) Conn() *Conn { return s.conn }

// Done is closed when the session has ended: its target detached or the
// connection closed.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns why the session ended, or nil while it is attached. The chain
// contains ErrSessionDetached or ErrDisconnected.
func (s *Session) Err() error {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	return s.endErr
}

func (s *Session) markEndedLocked(cause error) {
	if s.ended {
		return
	}
	s.ended = true
	s.endErr = cause
	close(s.done)
}

// Call sends method with params on this session and waits for the reply,
// which it decodes into result (if result is not nil). params may be nil, a
// cdproto params struct, or a jsonv2.Value holding raw JSON; result may be a
// *jsonv2.Value to keep the raw reply.
//
// Every call passes the stealth policy first; a refused call returns an
// error with CodePolicyDenied (or CodeMainWorldRefused) and nothing is sent.
// Grants for restricted calls travel in ctx (see WithGrant).
//
// Call returns when the reply arrives, when ctx ends (a cancelled call cannot
// be stopped in the browser; its late reply is dropped), when the session
// detaches (ErrSessionDetached) or when the connection closes
// (ErrDisconnected). Without a deadline on ctx, the connection's default call
// timeout applies.
func (s *Session) Call(ctx context.Context, method string, params, result any) error {
	c := s.conn
	raw, err := marshalParams(params)
	if err != nil {
		return action.Wrap(err, CodeProtocolError, "could not encode the parameters of "+method,
			"This is a bug in Reya Browser; please report it.")
	}

	info := CallInfo{SessionID: string(s.id), TargetType: s.targetType, Method: method, Params: raw}
	d := c.policy.Check(ctx, info)
	entry := AuditEntry{
		SessionID: info.SessionID, TargetType: s.targetType, Method: method,
		Verdict: d.Verdict, Rule: d.Rule, Reason: d.Reason,
	}
	if d.Grant != nil {
		entry.Grant, entry.GrantReason = d.Grant.Kind, d.Grant.Reason
	}
	c.report(d, info)
	if !d.Allowed() {
		c.audit.Record(entry)
		return d.Err()
	}
	if err := ctx.Err(); err != nil {
		return ctxErr(method, err)
	}

	id := c.nextID.Add(1)
	msg, err := jsonv2.Marshal(outMessage{ID: id, SessionID: string(s.id), Method: method, Params: raw})
	if err != nil {
		return action.Wrap(err, CodeProtocolError, "could not encode "+method,
			"This is a bug in Reya Browser; please report it.")
	}
	call := &pendingCall{ch: make(chan reply, 1), session: s, method: method}

	c.mu.Lock()
	switch {
	case c.closed:
		cause := c.closeErr
		c.mu.Unlock()
		return disconnectedErr(method, cause)
	case s.ended:
		c.mu.Unlock()
		return detachedErr(method, nil)
	}
	c.pending[id] = call
	c.mu.Unlock()

	if _, ok := ctx.Deadline(); !ok && c.callTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.callTimeout)
		defer cancel()
	}

	select {
	case c.writeCh <- writeReq{msg: msg, audit: entry}:
	case r := <-call.ch: // the session or connection ended before the write
		return r.err
	case <-ctx.Done():
		c.forget(id)
		return ctxErr(method, ctx.Err())
	}

	select {
	case r := <-call.ch:
		if r.err != nil {
			return r.err
		}
		if result == nil || len(r.result) == 0 {
			return nil
		}
		if err := jsonv2.Unmarshal(r.result, result, decodeOpts); err != nil {
			return malformedErr(method, err)
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		return ctxErr(method, ctx.Err())
	}
}

// marshalParams encodes params. nil, and values that encode as JSON null,
// mean "no params".
func marshalParams(params any) (jsonv2.Value, error) {
	if params == nil {
		return nil, nil
	}
	var raw jsonv2.Value
	if v, ok := params.(jsonv2.Value); ok {
		raw = v
	} else {
		b, err := jsonv2.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	if string(raw) == "null" {
		return nil, nil
	}
	return raw, nil
}

// OnEvent registers a synchronous handler for method (or AllEvents). It runs
// on the session's dispatcher goroutine, in event order, and must return
// quickly. A handler that panics is logged and skipped.
//
// The returned func removes the handler. When it returns, the handler is not
// running and will not run again, except when it is called from one of this
// session's handlers (then it cannot wait for the dispatcher it runs on; the
// handler is simply never called again). A handler must therefore not block
// on the goroutine that removes it.
func (s *Session) OnEvent(method string, fn func(Event)) (remove func()) {
	h := &handler{fn: fn}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if s.finished {
		return func() {}
	}
	old := s.handlers[method]
	next := make([]*handler, len(old), len(old)+1)
	copy(next, old)
	s.handlers[method] = append(next, h)
	s.updateWildLocked()
	return func() {
		h.removed.Store(true)
		s.unregister(method, h)
		if goid() != s.dispatcherID.Load() {
			h.mu.Lock() // wait for a run in progress
			h.mu.Unlock()
		}
	}
}

func (s *Session) unregister(method string, h *handler) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	old := s.handlers[method]
	next := make([]*handler, 0, len(old))
	for _, x := range old {
		if x != h {
			next = append(next, x)
		}
	}
	if len(next) == 0 {
		delete(s.handlers, method)
	} else {
		s.handlers[method] = next
	}
	s.updateWildLocked()
}

func (s *Session) updateWildLocked() {
	s.cachedWild = len(s.handlers[AllEvents]) > 0 || len(s.subs[AllEvents]) > 0
}

// Subscription is a channel of one method's event payloads (or of every
// event's payload, for AllEvents). Buffering starts when Listen returns.
type Subscription struct {
	s      *Session
	method string
	ch     chan jsonv2.Value
	err    error // guarded by s.cmu
	closed bool  // guarded by s.cmu
}

// C returns the channel of event payloads. It is closed when the
// subscription ends; Err then says why.
func (sub *Subscription) C() <-chan jsonv2.Value { return sub.ch }

// Err returns why the channel closed: ErrSubscriberLagged when the
// subscriber fell behind, an error wrapping ErrSessionDetached or
// ErrDisconnected when the session ended, and nil while open or after Close.
func (sub *Subscription) Err() error {
	sub.s.cmu.Lock()
	defer sub.s.cmu.Unlock()
	return sub.err
}

// Close ends the subscription and closes its channel. Calling it again is
// harmless.
func (sub *Subscription) Close() {
	sub.s.cmu.Lock()
	defer sub.s.cmu.Unlock()
	sub.s.dropSubLocked(sub, nil)
}

// Listen subscribes to method (or AllEvents) with the connection's default
// buffer (Options.SubscriberBuffer, 256 unless set). Use ListenBuffered for a
// burst-heavy method whose consumer may fall further behind.
func (s *Session) Listen(method string) *Subscription {
	return s.ListenBuffered(method, s.conn.subBuf)
}

// ListenBuffered subscribes to method (or AllEvents) with a buffer of buf
// payloads. If the session has already ended, the channel is closed at once.
func (s *Session) ListenBuffered(method string, buf int) *Subscription {
	if buf <= 0 {
		buf = 1
	}
	sub := &Subscription{s: s, method: method, ch: make(chan jsonv2.Value, buf)}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if s.finished {
		sub.err, sub.closed = s.finishErr, true
		close(sub.ch)
		return sub
	}
	m := s.subs[method]
	if m == nil {
		m = map[*Subscription]struct{}{}
		s.subs[method] = m
	}
	m[sub] = struct{}{}
	s.updateWildLocked()
	return sub
}

// Subscribe implements cdp.Session. The channel closes when the subscriber
// lags, the session ends, or cancel is called.
func (s *Session) Subscribe(method string) (<-chan jsonv2.Value, func()) {
	sub := s.Listen(method)
	return sub.ch, sub.Close
}

func (s *Session) dropSubLocked(sub *Subscription, err error) {
	if sub.closed {
		return
	}
	sub.closed, sub.err = true, err
	close(sub.ch)
	if m := s.subs[sub.method]; m != nil {
		delete(m, sub)
		if len(m) == 0 {
			delete(s.subs, sub.method)
		}
	}
	s.updateWildLocked()
}

// enqueue queues ev for delivery and reports whether it was accepted (false
// once the session has ended).
func (s *Session) enqueue(ev Event) bool {
	c := s.conn
	accepted, shed, overflow := s.mb.put(ev, c.mbEvents, c.mbBytes)
	if shed > 0 {
		c.dropped.Add(uint64(shed))
		s.dropped.Add(uint64(shed))
		s.overflow.signal(s, shed)
		c.log.Warn("cdp event queue overflow; dropped oldest non-critical events",
			"session", string(s.id), "dropped", shed)
		c.notify(Notice{Type: NoticeOverflow, SessionID: s.id, Data: map[string]any{"dropped": shed}})
	}
	if overflow {
		// Only critical events are left and there are too many of them.
		// Losing them silently would corrupt target and frame state, so
		// the session fails loudly instead.
		c.log.Error("cdp event queue past its hard cap; failing the session", "session", string(s.id))
		c.notify(Notice{Type: NoticeOverflow, SessionID: s.id, Data: map[string]any{"fatal": true}})
		if s == c.browser {
			c.shutdown(action.Wrap(ErrEventOverflow, CodeProtocolError,
				"the browser session's event queue overflowed", "Too many target events arrived at once; start a new session."))
		} else {
			c.detach(s.id, ErrEventOverflow)
		}
	}
	return accepted
}

// dispatch delivers queued events until the mailbox is closed and drained.
func (s *Session) dispatch() {
	defer s.conn.wg.Done()
	defer s.conn.track()()
	s.dispatcherID.Store(goid())
	for {
		batch, endErr := s.mb.take()
		if batch == nil {
			s.finish(endErr)
			return
		}
		for i := range batch {
			s.deliver(&batch[i])
		}
		s.mb.recycle(batch)
	}
}

func (s *Session) deliver(ev *Event) {
	s.cmu.Lock()
	hs := s.handlers[ev.Method]
	var wild []*handler
	if s.cachedWild {
		wild = s.handlers[AllEvents]
		s.sendLocked(AllEvents, ev.Params)
	}
	s.sendLocked(ev.Method, ev.Params)
	s.cmu.Unlock()

	for _, h := range hs {
		s.run(h, ev)
	}
	for _, h := range wild {
		s.run(h, ev)
	}
	if ev.release != nil {
		ev.release()
	}
}

// sendLocked offers the payload to every subscriber of key without blocking.
// A subscriber with a full buffer is dropped.
func (s *Session) sendLocked(key string, params jsonv2.Value) {
	for sub := range s.subs[key] {
		select {
		case sub.ch <- params:
		default:
			s.dropSubLocked(sub, ErrSubscriberLagged)
			s.conn.lagged.Add(1)
			s.conn.log.Warn("cdp subscriber lagged; dropped", "session", string(s.id), "method", key)
		}
	}
}

func (s *Session) run(h *handler, ev *Event) {
	if h.removed.Load() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.removed.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.conn.log.Error("cdp event handler panicked", "method", ev.Method, "panic", fmt.Sprint(r),
				"stack", string(debug.Stack()))
		}
	}()
	h.fn(*ev)
}

// finish closes every subscription with err and drops the handlers.
func (s *Session) finish(err error) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.finished, s.finishErr = true, err
	for _, m := range s.subs {
		for sub := range m {
			s.dropSubLocked(sub, err)
		}
	}
	for _, hs := range s.handlers {
		for _, h := range hs {
			h.removed.Store(true)
		}
	}
	clear(s.handlers)
	s.cachedWild = false
}

// String returns a short description for logs.
func (s *Session) String() string {
	if s.id == "" {
		return "browser"
	}
	return fmt.Sprintf("%s(%s)", s.targetType, s.id)
}

// mailbox is a session's event queue: written by the reader, drained by the
// dispatcher. It never blocks the reader. Past its soft cap it sheds the
// oldest events except the critical families, whose loss would corrupt the
// target and frame state machines.
type mailbox struct {
	mu     sync.Mutex
	q      []Event
	spare  []Event
	bytes  int
	held   bool // events queue up but are not handed out until release
	closed bool
	endErr error
	wake   chan struct{}
}

func (m *mailbox) init() { m.wake = make(chan struct{}, 1) }

func eventSize(ev *Event) int { return len(ev.Params) + len(ev.Method) + 64 }

func isCritical(method string) bool {
	return strings.HasPrefix(method, "Target.") ||
		strings.HasPrefix(method, "Inspector.") ||
		strings.HasPrefix(method, "Page.frame")
}

// put appends ev. It reports whether ev was accepted, how many events were
// shed to stay under the soft cap, and whether the queue is past its hard cap
// even after shedding (only critical events left).
func (m *mailbox) put(ev Event, maxEvents, maxBytes int) (accepted bool, shed int, overflow bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false, 0, false
	}
	m.q = append(m.q, ev)
	m.bytes += eventSize(&ev)
	if len(m.q) > maxEvents || m.bytes > maxBytes {
		shed = m.shedLocked(maxEvents*9/10, maxBytes*9/10)
		overflow = len(m.q) > hardCapFactor*maxEvents || m.bytes > hardCapFactor*maxBytes
	}
	m.mu.Unlock()
	m.signal()
	return true, shed, overflow
}

// release lets a held mailbox hand out its events.
func (m *mailbox) release() {
	m.mu.Lock()
	m.held = false
	m.mu.Unlock()
	m.signal()
}

// shedLocked drops the oldest non-critical events until the queue is at or
// under the low-water marks (or only critical events are left).
func (m *mailbox) shedLocked(lowEvents, lowBytes int) int {
	excessN := len(m.q) - lowEvents
	excessB := m.bytes - lowBytes
	w, dropped := 0, 0
	for i := range m.q {
		ev := &m.q[i]
		if (excessN > 0 || excessB > 0) && !isCritical(ev.Method) {
			sz := eventSize(ev)
			excessN--
			excessB -= sz
			m.bytes -= sz
			dropped++
			continue
		}
		m.q[w] = *ev
		w++
	}
	clear(m.q[w:])
	m.q = m.q[:w]
	return dropped
}

func (m *mailbox) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// close stops accepting events. The dispatcher still delivers what is queued,
// then finishes with err.
func (m *mailbox) close(err error) {
	m.mu.Lock()
	if !m.closed {
		m.closed, m.endErr = true, err
	}
	m.mu.Unlock()
	m.signal()
}

// take waits for events and returns them all. Once the mailbox is closed
// and empty it returns a nil batch and the reason it was closed. A held
// mailbox hands out nothing until it is released or closed.
func (m *mailbox) take() (batch []Event, endErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for (len(m.q) == 0 || m.held) && !m.closed {
		m.mu.Unlock()
		<-m.wake
		m.mu.Lock()
	}
	if len(m.q) == 0 {
		if m.endErr == nil {
			return nil, ErrDisconnected
		}
		return nil, m.endErr
	}
	batch, m.q = m.q, m.spare[:0]
	m.spare = nil
	m.bytes = 0
	return batch, nil
}

// recycle hands a delivered batch back for reuse. Very large buffers are
// dropped so a burst does not pin memory.
func (m *mailbox) recycle(batch []Event) {
	clear(batch)
	if cap(batch) > 4096 {
		return
	}
	m.mu.Lock()
	m.spare = batch[:0]
	m.mu.Unlock()
}
