package cdp

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// DroppedEvents returns how many of this session's events have been shed
// so far because its event queue was full (see Options.MailboxEvents and
// Options.MailboxBytes). Only non-critical events are ever shed; when even
// critical events would have to go, the session fails instead and Err
// reports ErrEventOverflow.
func (s *Session) DroppedEvents() uint64 { return s.dropped.Load() }

// OnOverflow registers fn to learn that this session shed events, with the
// number shed since fn was last called. Counts are coalesced, so one call
// can cover several overflows; DroppedEvents has the running total.
//
// fn runs on a goroutine of its own, never on the reader or the session's
// dispatcher, so it cannot stall event delivery and may call back into the
// session or the connection (Call, OnEvent, OnOverflow, its own remove func,
// Close). Calls for one session are serialised. A slow fn only delays later
// reports, which keep accumulating meanwhile.
//
// The returned func removes the registration. Once it returns, fn is not
// running (unless remove was called from fn itself) and will not be called
// again.
func (s *Session) OnOverflow(fn func(dropped int)) (remove func()) {
	return s.overflow.add(fn)
}

// overflowSignal fans shed counts out to OnOverflow registrations from a
// goroutine started on demand and gone once there is nothing to report.
type overflowSignal struct {
	mu       sync.Mutex
	handlers []*overflowHandler // copy-on-write; read without mu while running
	pending  int
	running  bool

	runner atomic.Uint64 // goroutine id of the running deliverer, or 0
}

type overflowHandler struct {
	fn      func(dropped int)
	removed atomic.Bool
	mu      sync.Mutex // held while fn runs
}

func (o *overflowSignal) add(fn func(int)) func() {
	h := &overflowHandler{fn: fn}
	o.mu.Lock()
	next := make([]*overflowHandler, len(o.handlers), len(o.handlers)+1)
	copy(next, o.handlers)
	o.handlers = append(next, h)
	o.mu.Unlock()
	return func() {
		if h.removed.Swap(true) {
			return
		}
		o.mu.Lock()
		next := make([]*overflowHandler, 0, len(o.handlers))
		for _, x := range o.handlers {
			if x != h {
				next = append(next, x)
			}
		}
		o.handlers = next
		o.mu.Unlock()
		if goid() != o.runner.Load() {
			h.mu.Lock() // wait for a run in progress
			h.mu.Unlock()
		}
	}
}

// signal records n shed events. It never blocks: it is called by the reader.
func (o *overflowSignal) signal(s *Session, n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.handlers) == 0 {
		return
	}
	o.pending += n
	if !o.running {
		o.running = true
		go o.run(s)
	}
}

func (o *overflowSignal) run(s *Session) {
	defer s.conn.track()()
	id := goid()
	o.runner.Store(id)
	defer o.runner.CompareAndSwap(id, 0)
	for {
		o.mu.Lock()
		n, hs := o.pending, o.handlers
		o.pending = 0
		if n == 0 || len(hs) == 0 {
			o.running = false
			o.mu.Unlock()
			return
		}
		o.mu.Unlock()
		for _, h := range hs {
			o.deliver(s, h, n)
		}
	}
}

func (o *overflowSignal) deliver(s *Session, h *overflowHandler, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.removed.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.conn.log.Error("cdp overflow callback panicked", "session", string(s.id), "panic", fmt.Sprint(r))
		}
	}()
	h.fn(n)
}
