package cdp

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
)

// Defaults for Options.
const (
	DefaultCallTimeout      = 30 * time.Second
	DefaultMailboxEvents    = 50_000
	DefaultMailboxBytes     = 128 << 20
	DefaultSubscriberBuffer = 256
)

// A session's mailbox fails the session once it holds more than
// hardCapFactor times its soft cap even after shedding, which can only happen
// when critical events (which are never shed) pile up.
const hardCapFactor = 2

// Notice types emitted through Options.OnNotice. The event bus publishes them
// under the same names.
const (
	// NoticePolicyDenied: a call broke a policy rule. Data: method, rule,
	// reason, mode, sent (true in ModeOff, where the call went out anyway).
	NoticePolicyDenied = "cdp.policy_denied"
	// NoticeDetectable: a call that pages can observe was sent (a granted
	// main-world call, or anything warned in ModeOff). Data: method, reason,
	// and grant_reason when a grant was used.
	NoticeDetectable = "stealth.detectable"
	// NoticeOverflow: a session's event mailbox hit its soft cap and the
	// oldest non-critical events were dropped (Data: dropped), or it hit the
	// hard cap and the session was failed (Data: fatal=true). A holder of
	// the session can use Session.OnOverflow or Session.DroppedEvents instead.
	NoticeOverflow = "cdp.overflow"
	// NoticeDisconnected: the connection closed. Data: error.
	NoticeDisconnected = "cdp.disconnected"
)

// Notice is something the connection reports to its owner, which publishes it
// on the event bus.
type Notice struct {
	Type      string
	SessionID target.SessionID
	Data      map[string]any
}

// Options configures a Conn. The zero value is usable.
type Options struct {
	// Policy is the stealth call policy. Nil means NewPolicy(ModeStandard).
	Policy *Policy

	// Audit receives one entry per call. Nil means a new log with
	// DefaultAuditEntries capacity; read it back with Conn.Audit.
	Audit *AuditLog

	// CallTimeout applies to calls whose context has no deadline. Zero means
	// DefaultCallTimeout; negative means no default timeout.
	CallTimeout time.Duration

	// OnNotice receives notices, one at a time and in order, from a
	// goroutine of its own that Close does not wait for; it may call
	// Conn.Close. Notices are delivered shortly after the event that caused
	// them, not before Call returns. If the callback falls more than 10 000
	// notices behind, newer ones are dropped and logged. Nil drops notices.
	OnNotice func(Notice)

	// Logger receives diagnostics (grants used, policy refusals, overflow,
	// handler panics). Nil discards them.
	Logger *slog.Logger

	// MailboxEvents and MailboxBytes are the soft cap of each session's
	// event queue. Past it, the oldest events outside the Target, Inspector
	// and Page.frame* families are dropped. Zero means the defaults.
	MailboxEvents int
	MailboxBytes  int

	// SubscriberBuffer is the channel buffer of each subscription made with
	// Listen or Subscribe (ListenBuffered picks its own). A subscriber whose
	// buffer fills is dropped (ErrSubscriberLagged). Zero means
	// DefaultSubscriberBuffer.
	SubscriberBuffer int
}

// Stats are counters for diagnostics and tests.
type Stats struct {
	Pending           int    // calls waiting for a reply
	Sessions          int    // attached sessions, including the browser session
	LateReplies       uint64 // replies whose caller had already given up
	UnroutedEvents    uint64 // events for a session id we do not know
	MalformedMessages uint64 // incoming messages that did not decode
	DroppedEvents     uint64 // events shed by full mailboxes
	LaggedSubscribers uint64 // subscriptions dropped for not keeping up
}

// Conn is one CDP connection to a browser. It owns a reader goroutine that
// never blocks on consumers, a writer goroutine, and one dispatcher goroutine
// per attached session. Sessions are flat: every target session shares the
// connection and is addressed by its sessionId.
//
// Sessions for targets appear on their own: when the browser reports
// Target.attachedToTarget, the reader registers the new session before it
// reads the next message, so none of the new session's events is lost. When
// the browser reports Target.detachedFromTarget, the session ends and its
// pending calls fail with ErrSessionDetached.
type Conn struct {
	t           Transport
	policy      *Policy
	audit       *AuditLog
	log         *slog.Logger
	notifier    notifier
	callTimeout time.Duration
	mbEvents    int
	mbBytes     int
	subBuf      int

	nextID atomic.Int64

	mu       sync.Mutex
	pending  map[int64]*pendingCall
	sessions map[target.SessionID]*Session
	closed   bool
	closeErr error

	browser *Session
	writeCh chan writeReq
	done    chan struct{}
	wg      sync.WaitGroup
	own     sync.Map // goroutine ids of the reader, writer and dispatchers

	lateReplies, unrouted, malformed, dropped, lagged atomic.Uint64
}

type pendingCall struct {
	ch      chan reply // cap 1; exactly one send, by whoever removes the call from pending
	session *Session
	method  string
}

type reply struct {
	result jsonv2.Value
	err    error
}

type writeReq struct {
	msg   []byte
	audit AuditEntry
}

// NewConn starts a connection over t. The connection owns t from now on and
// closes it when the connection ends.
func NewConn(t Transport, opts Options) *Conn {
	c := &Conn{
		t:           t,
		policy:      opts.Policy,
		audit:       opts.Audit,
		log:         opts.Logger,
		callTimeout: opts.CallTimeout,
		mbEvents:    opts.MailboxEvents,
		mbBytes:     opts.MailboxBytes,
		subBuf:      opts.SubscriberBuffer,
		pending:     map[int64]*pendingCall{},
		sessions:    map[target.SessionID]*Session{},
		writeCh:     make(chan writeReq),
		done:        make(chan struct{}),
	}
	if c.policy == nil {
		c.policy = NewPolicy(ModeStandard)
	}
	if c.audit == nil {
		c.audit = NewAuditLog(0)
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	c.notifier = notifier{fn: opts.OnNotice, log: c.log}
	if c.callTimeout == 0 {
		c.callTimeout = DefaultCallTimeout
	}
	if c.mbEvents <= 0 {
		c.mbEvents = DefaultMailboxEvents
	}
	if c.mbBytes <= 0 {
		c.mbBytes = DefaultMailboxBytes
	}
	if c.subBuf <= 0 {
		c.subBuf = DefaultSubscriberBuffer
	}
	c.browser = newSession(c, "", "", "browser", nil)
	c.sessions[""] = c.browser
	c.wg.Add(3)
	go c.browser.dispatch()
	go c.readLoop()
	go c.writeLoop()
	return c
}

// Browser returns the browser-level session (the empty session id).
func (c *Conn) Browser() *Session { return c.browser }

// Session returns the attached session with id, or nil.
func (c *Conn) Session(id target.SessionID) *Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessions[id]
}

// Sessions returns every attached session, including the browser session.
func (c *Conn) Sessions() []*Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*Session, 0, len(c.sessions))
	for _, s := range c.sessions {
		out = append(out, s)
	}
	return out
}

// Policy returns the connection's call policy.
func (c *Conn) Policy() *Policy { return c.policy }

// Audit returns the connection's audit log.
func (c *Conn) Audit() *AuditLog { return c.audit }

// Done is closed when the connection has ended.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil while it is open. The error
// carries CodeDisconnected, or CodeProtocolError when the browser sent
// something this client cannot accept.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeErr
}

// Stats returns the connection's counters.
func (c *Conn) Stats() Stats {
	c.mu.Lock()
	st := Stats{Pending: len(c.pending), Sessions: len(c.sessions)}
	c.mu.Unlock()
	st.LateReplies = c.lateReplies.Load()
	st.UnroutedEvents = c.unrouted.Load()
	st.MalformedMessages = c.malformed.Load()
	st.DroppedEvents = c.dropped.Load()
	st.LaggedSubscribers = c.lagged.Load()
	return st
}

var errClosedByClient = errors.New("closed by the client")

// Close ends the connection: pending calls fail at once with ErrDisconnected,
// every session ends, the transport closes, and Close returns after all of
// the connection's goroutines have stopped. Calling it again is harmless.
//
// Close may be called from OnNotice and from an event handler. From a
// handler (or any goroutine of the connection) it cannot wait for its own
// goroutine, so it ends the connection and returns without waiting; the
// remaining goroutines stop on their own right after.
func (c *Conn) Close() error {
	c.shutdown(action.Wrap(errors.Join(ErrDisconnected, errClosedByClient), CodeDisconnected,
		"the browser connection was closed", "Start a new session."))
	if _, reentered := c.own.Load(goid()); reentered {
		return nil
	}
	c.wg.Wait()
	return nil
}

// track registers the calling goroutine as one of the connection's own until
// the returned func runs.
func (c *Conn) track() (untrack func()) {
	id := goid()
	c.own.Store(id, struct{}{})
	return func() { c.own.Delete(id) }
}

// shutdown ends the connection with cause. It does not wait for goroutines,
// so the reader and writer can call it.
func (c *Conn) shutdown(cause error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = cause
	calls := c.pending
	c.pending = map[int64]*pendingCall{}
	endErr := errors.Join(ErrDisconnected, cause)
	ended := make([]*Session, 0, len(c.sessions))
	for id, s := range c.sessions {
		s.markEndedLocked(endErr)
		ended = append(ended, s)
		delete(c.sessions, id)
	}
	c.mu.Unlock()

	close(c.done)
	for _, call := range calls {
		call.ch <- reply{err: disconnectedErr(call.method, cause)}
	}
	for _, s := range ended {
		s.mb.close(endErr)
	}
	_ = c.t.Close()
	if !errors.Is(cause, errClosedByClient) {
		c.log.Warn("cdp connection ended", "err", cause)
	}
	c.notify(Notice{Type: NoticeDisconnected, Data: map[string]any{"error": cause.Error()}})
}

func (c *Conn) notify(n Notice) { c.notifier.notify(n) }

func (c *Conn) writeLoop() {
	defer c.wg.Done()
	defer c.track()()
	for {
		select {
		case req := <-c.writeCh:
			// Record before writing: the reply can arrive (and Call
			// return) before WriteMessage does, and an audit must never
			// miss a call that may have reached the browser.
			seq := c.audit.Record(req.audit)
			if err := c.t.WriteMessage(req.msg); err != nil {
				c.audit.markWriteFailed(seq)
				c.shutdown(action.Wrap(errors.Join(ErrDisconnected, err), CodeDisconnected,
					"writing to the browser failed", "The browser probably exited."))
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *Conn) readLoop() {
	defer c.wg.Done()
	defer c.track()()
	for {
		msg, err := c.t.ReadMessage()
		if err != nil {
			c.shutdown(readErr(err))
			return
		}
		c.handle(msg)
	}
}

func readErr(err error) error {
	switch {
	case errors.Is(err, ErrMessageTooLarge):
		return action.Wrap(err, CodeProtocolError, "the browser sent a message larger than the size limit",
			"Raise cdp.max_message if the page legitimately produces such large messages.")
	case errors.Is(err, io.EOF):
		return action.Wrap(errors.Join(ErrDisconnected, err), CodeDisconnected,
			"the browser closed the connection", "The browser exited or crashed.")
	default:
		return action.Wrap(errors.Join(ErrDisconnected, err), CodeDisconnected,
			"reading from the browser failed", "The browser exited or crashed.")
	}
}

// inMessage is any message from the browser: a reply (ID set) or an event
// (Method set).
type inMessage struct {
	ID        int64        `json:"id,omitzero"`
	SessionID string       `json:"sessionId,omitzero"`
	Method    string       `json:"method,omitzero"`
	Params    jsonv2.Value `json:"params,omitzero"`
	Result    jsonv2.Value `json:"result,omitzero"`
	Error     *wireError   `json:"error,omitzero"`
}

type wireError struct {
	Code    int64        `json:"code"`
	Message string       `json:"message"`
	Data    jsonv2.Value `json:"data,omitzero"`
}

// outMessage is a call to the browser.
type outMessage struct {
	ID        int64        `json:"id"`
	SessionID string       `json:"sessionId,omitzero"`
	Method    string       `json:"method"`
	Params    jsonv2.Value `json:"params,omitzero"`
}

// decodeOpts accepts the lone UTF-16 surrogates that page strings (titles,
// console text) can contain; rejecting them would fail unrelated calls.
var decodeOpts = jsonv2.AllowInvalidUTF8(true)

func (c *Conn) handle(b []byte) {
	var m inMessage
	if err := jsonv2.Unmarshal(b, &m, decodeOpts); err != nil {
		c.malformed.Add(1)
		c.log.Debug("cdp: dropping malformed message", "err", err)
		return
	}
	switch {
	case m.Method != "":
		c.route(&m)
	case m.ID != 0:
		c.resolve(&m)
	default:
		c.malformed.Add(1)
	}
}

func (c *Conn) resolve(m *inMessage) {
	c.mu.Lock()
	call := c.pending[m.ID]
	delete(c.pending, m.ID)
	c.mu.Unlock()
	if call == nil {
		c.lateReplies.Add(1)
		return
	}
	if m.Error != nil {
		pe := &ProtocolError{Method: call.method, Code: m.Error.Code, Message: m.Error.Message}
		if len(m.Error.Data) > 0 {
			var s string
			if jsonv2.Unmarshal(m.Error.Data, &s, decodeOpts) == nil {
				pe.Data = s
			} else {
				pe.Data = string(m.Error.Data)
			}
		}
		call.ch <- reply{err: protocolErr(pe)}
		return
	}
	call.ch <- reply{result: m.Result}
}

type attachedParams struct {
	SessionID  target.SessionID `json:"sessionId"`
	TargetInfo struct {
		TargetID target.ID `json:"targetId"`
		Type     string    `json:"type"`
	} `json:"targetInfo"`
}

type detachedParams struct {
	SessionID target.SessionID `json:"sessionId"`
}

func (c *Conn) route(m *inMessage) {
	sid := target.SessionID(m.SessionID)
	var child *Session
	if m.Method == target.AttachedToTarget.Method {
		var p attachedParams
		if err := jsonv2.Unmarshal(m.Params, &p, decodeOpts); err == nil && p.SessionID != "" {
			child = c.attach(sid, p)
		}
	}
	c.mu.Lock()
	s := c.sessions[sid]
	c.mu.Unlock()
	if s == nil {
		c.unrouted.Add(1)
		if child != nil {
			child.mb.release()
		}
		return
	}
	ev := Event{SessionID: sid, Method: m.Method, Params: m.Params}
	if child != nil {
		// The child's events wait until the parent's handlers have seen
		// attachedToTarget, so a handler that sets up the new session
		// (registers its own handlers, starts hooks) misses none of them.
		ev.release = child.mb.release
	}
	if !s.enqueue(ev) && child != nil {
		child.mb.release()
	}
	if m.Method == target.DetachedFromTarget.Method {
		var p detachedParams
		if err := jsonv2.Unmarshal(m.Params, &p, decodeOpts); err == nil && p.SessionID != "" {
			c.detach(p.SessionID, nil)
		}
	}
}

// attach registers a session reported by Target.attachedToTarget on parentID
// and returns it, or nil if it was not new. Its dispatcher runs, but holds the
// session's events until the mailbox is released.
func (c *Conn) attach(parentID target.SessionID, p attachedParams) *Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sessions[p.SessionID] != nil {
		return nil
	}
	s := newSession(c, p.SessionID, p.TargetInfo.TargetID, p.TargetInfo.Type, c.sessions[parentID])
	s.mb.held = true
	c.sessions[p.SessionID] = s
	c.wg.Add(1)
	go s.dispatch()
	return s
}

// detach ends the session with id and every session attached through it,
// and fails their pending calls with ErrSessionDetached (joined with cause,
// if any).
func (c *Conn) detach(id target.SessionID, cause error) {
	c.mu.Lock()
	root := c.sessions[id]
	if root == nil || root == c.browser {
		c.mu.Unlock()
		return
	}
	endErr := ErrSessionDetached
	if cause != nil {
		endErr = errors.Join(ErrSessionDetached, cause)
	}
	ended := map[*Session]bool{}
	var mark func(s *Session)
	mark = func(s *Session) {
		ended[s] = true
		s.markEndedLocked(endErr)
		delete(c.sessions, s.id)
		for _, child := range c.sessions {
			if child.parent == s && !ended[child] {
				mark(child)
			}
		}
	}
	mark(root)
	var calls []*pendingCall
	for cid, call := range c.pending {
		if ended[call.session] {
			calls = append(calls, call)
			delete(c.pending, cid)
		}
	}
	c.mu.Unlock()

	for _, call := range calls {
		call.ch <- reply{err: detachedErr(call.method, cause)}
	}
	for s := range ended {
		s.mb.close(endErr)
	}
}

func (c *Conn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// report logs a policy decision and emits the matching notices.
func (c *Conn) report(d Decision, info CallInfo) {
	sid := target.SessionID(info.SessionID)
	switch d.Verdict {
	case VerdictDenied, VerdictWarned:
		sent := d.Verdict == VerdictWarned
		c.log.Warn("cdp policy violation", "method", info.Method, "rule", d.Rule, "reason", d.Reason,
			"mode", c.policy.Mode().String(), "sent", sent, "session", info.SessionID)
		c.notify(Notice{Type: NoticePolicyDenied, SessionID: sid, Data: map[string]any{
			"method": info.Method, "rule": d.Rule, "reason": d.Reason,
			"mode": c.policy.Mode().String(), "sent": sent,
		}})
	case VerdictGranted:
		c.log.Info("cdp grant used", "method", info.Method, "grant", d.Grant.Kind.String(),
			"grant_reason", d.Grant.Reason, "session", info.SessionID)
	}
	if d.Detectable {
		data := map[string]any{"method": info.Method, "reason": d.Reason}
		if d.Grant != nil {
			data["grant_reason"] = d.Grant.Reason
		}
		c.notify(Notice{Type: NoticeDetectable, SessionID: sid, Data: data})
	}
}
