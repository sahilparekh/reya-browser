// Package events is the daemon's in-process event bus.
//
// Every notable thing (a tab opened, a dialog shown, a browser crash, a network response) is published here
// once, and every surface (agent notices, the events tool, REST, WebSocket streams, recorders) reads it from
// here. Events get one global, increasing sequence number, so a single cursor works across sessions.
//
// Storage is one bounded ring per session plus one for daemon-wide events, so a chatty session cannot push
// a quiet session's history out. Readers page with ReadSince/Read, or block with Wait; a reader whose cursor
// has fallen out of retention is told so with a Gap instead of silently missing events. Live consumers
// Subscribe; publishing never blocks on them, and a consumer that falls behind is dropped with an error that
// says where to resume reading.
package events

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// Event is the envelope every published event uses.
type Event struct {
	// Seq is assigned by the bus: global, starts at 1, increases by one per stored event.
	Seq uint64 `json:"seq"`
	// Session is the session id, or "" for daemon-wide events.
	Session string `json:"session"`
	// Tab is the tab id within the session ("t1", "t2", ...), if any.
	Tab string `json:"tab,omitempty"`
	// Type is a dotted name such as "tab.opened" or "network.response".
	Type string `json:"type"`
	// TS is assigned by the bus when the event is stored.
	TS time.Time `json:"ts"`
	// Data is the JSON payload. Events handed out by the bus share their Data with its buffers: treat it as
	// read-only.
	Data json.RawMessage `json:"data"`
	// Private marks an event of a session captured while a person had it under a private pause.
	// Readers for agents never see it (Filter.Private); it is set when the event is stored.
	Private bool `json:"private,omitempty"`
	// Stamp is the count of the bus's clock (Config.Known) when what the event tells of was
	// captured. A publisher that judged the event's text itself sets it to the count it read
	// before judging; the bus stamps every other event as it comes in, before any transformer
	// runs. Readers for agents never see an event whose stamp is no longer fresh
	// (Filter.Stale).
	Stamp uint64 `json:"-"`

	// side is set on an event of a side type while it is fanned out.
	side bool
}

// Gap tells a reader that events it asked for are gone because they left retention.
type Gap struct {
	// Oldest is the oldest retained event newer than the cursor among the rings this read covers, that is,
	// where reading resumes; it is Head()+1 when those rings hold nothing newer than the cursor.
	Oldest uint64 `json:"oldest"`
	// Dropped is how many events with seq in (cursor, Page.Next] were lost from the rings this read covers,
	// counted before type and tab filtering. Each loss is reported once, on the page whose range covers it,
	// so summing Dropped over a paged or followed read gives the total loss.
	//
	// It is exact except in these cases, where it is an upper bound: (1) the cursor, or a Next cut short by
	// the limit in an all-sessions read, falls inside the evicted part of a ring more than 1024 evictions
	// before that ring's latest eviction, and is not one of the last 128 cursors that ring handed out as
	// Next (a reader passing back the Next it was given, a reader near the retention frontier, and a cursor
	// older than everything a ring ever stored are always exact); (2) the
	// cursor falls inside the seq range of a closed session released so long ago that only a summary of it
	// remains (after 256 more recent releases).
	Dropped uint64 `json:"dropped"`
}

// Page is one read result.
type Page struct {
	// Events are the matching events with seq > the cursor, oldest first.
	Events []Event `json:"events"`
	// Next is the cursor to pass on the following read. It covers every event that was considered, matching
	// or not, so the next read never rescans or repeats.
	Next uint64 `json:"next"`
	// More is true when the page was cut short, by the limit or by the per-read scan cap, and the caller
	// should read again from Next right away. A page cut by the scan cap may hold no events.
	More bool `json:"more"`
	// Gap is set when events after the cursor were lost, or when the cursor was ahead of the bus (a cursor
	// from before a daemon restart); in that case the read restarts from the beginning.
	Gap *Gap `json:"gap,omitempty"`
	// Hidden counts the events this read passed over because they were captured before the
	// service learned a value it hides (Event.Stamp). They matched the filter otherwise. The
	// count says nothing of what they held: every event from before the change is passed over.
	Hidden int `json:"hidden,omitempty"`
}

// Bus is the event bus contract that producers and consumers depend on. *Broker implements it.
type Bus interface {
	// Publish runs the transformers, then assigns Seq and TS, stores the event and fans it out. It never
	// blocks on consumers. It returns the assigned seq, or 0 if the event was dropped.
	Publish(e Event) uint64
	// ReadSince returns matching events with seq > since, at most limit of them.
	ReadSince(f Filter, since uint64, limit int) (evs []Event, next uint64, gap *Gap)
	// Subscribe starts live delivery of matching events into a channel with buf slots.
	Subscribe(f Filter, buf int) Subscription
	// AddTransformer appends a transformer that runs before storage.
	AddTransformer(t Transformer)
}

// Defaults for Config and read limits.
const (
	DefaultMaxEvents        = 10_000
	DefaultMaxBytes         = 16 << 20
	DefaultClosedRetention  = 10 * time.Minute
	DefaultSubscriberBuffer = 1024
	DefaultReadLimit        = 100
	MaxReadLimit            = 1000
	DefaultMaxScan          = 4096
)

// Released closed-session rings are kept in three tiers so losses can still be reported: the newest
// maxTombstones keep their full loss index, the next maxCompact keep a per-session summary, and older ones
// are folded into one aggregate that only all-sessions readers consult.
const (
	maxTombstones = 256
	maxCompact    = 1024
)

// Config tunes a Broker. Zero fields take the defaults.
type Config struct {
	// MaxEvents caps each ring's event count.
	MaxEvents int
	// MaxBytes caps each ring's approximate memory use.
	MaxBytes int64
	// ClosedRetention is how long a closed session's ring stays readable.
	ClosedRetention time.Duration
	// MaxScan caps how many stored events one read examines while holding the bus lock, so a selective
	// filter over full rings cannot stall publishers. A read that hits it returns More=true.
	MaxScan int
	// Now is the clock; tests inject a fake one.
	Now func() time.Time
	// Side are event types kept apart, in a small ring of their own per session (SideMaxEvents):
	// a stream of them never pushes other events out. Readers and subscribers get them only when
	// their filter names them; an empty type list, or "*", leaves them out.
	Side []string
	// SideMaxEvents caps each side ring (default DefaultSideMaxEvents).
	SideMaxEvents int
	// Known, if set, counts the changes to the set of values the service hides. Every event is
	// stamped with it (Event.Stamp), and readers that do not ask for stale events
	// (Filter.Stale) get only the events whose stamp is fresh. Nil stamps nothing and shows
	// everything.
	Known *epoch.Clock
}

// DefaultSideMaxEvents is the default size of a session's side ring.
const DefaultSideMaxEvents = 1000

// Broker is the in-memory Bus. All methods are safe for concurrent use. The zero value is not usable; call New.
type Broker struct {
	cfg Config

	tmu          sync.Mutex // serializes AddTransformer
	transformers atomic.Pointer[[]Transformer]

	// mu guards everything below. Assigning a seq, storing the event and fanning it out happen under one
	// lock, so a reader never sees seq N+1 before seq N and a cursor can never skip an event.
	mu       sync.Mutex
	seq      uint64
	rings    map[string]*ring
	side     map[string]*ring // side-type events, by session; released with the session's ring
	sideSet  map[string]bool
	closing  int       // rings with closedAt set
	nextReap time.Time // earliest reap deadline among closing rings
	dead     []*ring   // released rings, emptied but keeping their loss index; oldest first
	compact  []tomb    // older released rings, summarized; oldest first
	ancient  tomb      // released rings beyond that, folded together
	subs     []*subscription
	wake     chan struct{} // closed on the next publish; created lazily by waiters
	closed   bool
}

var _ Bus = (*Broker)(nil)

// New returns an empty Broker.
func New(cfg Config) *Broker {
	if cfg.MaxEvents <= 0 {
		cfg.MaxEvents = DefaultMaxEvents
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.ClosedRetention <= 0 {
		cfg.ClosedRetention = DefaultClosedRetention
	}
	if cfg.MaxScan <= 0 {
		cfg.MaxScan = DefaultMaxScan
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SideMaxEvents <= 0 {
		cfg.SideMaxEvents = DefaultSideMaxEvents
	}
	b := &Broker{cfg: cfg, rings: make(map[string]*ring), side: make(map[string]*ring), sideSet: map[string]bool{}}
	for _, t := range cfg.Side {
		b.sideSet[t] = true
	}
	return b
}

// compile compiles f for this bus: whether it names a side type.
func (b *Broker) compile(f Filter) matcher {
	m := f.compile()
	m.known = b.cfg.Known
	for _, g := range m.types {
		for t := range b.sideSet {
			if g.match(t) {
				m.side = true
			}
		}
	}
	return m
}

// Publish implements Bus. The event's Data is copied, so the caller may reuse its buffer. Publishing after
// Close is a no-op that returns 0.
func (b *Broker) Publish(e Event) uint64 {
	// The stamp is read before a transformer masks the event: an event masked with a value
	// must not carry a stamp from before the value was known as if it were judged with it.
	if now := b.cfg.Known.Now(); e.Stamp == 0 || e.Stamp > now {
		e.Stamp = now
	}
	out, ok, failed := b.runTransformers(e)
	if failed >= 0 {
		// The transformer chain is bypassed for this notice: it carries no payload, and running the
		// failing transformer again could recurse.
		out, ok = transformErrorEvent(e, failed), true
	}
	if !ok {
		return 0
	}
	out.Stamp = e.Stamp // a transformer does not set it
	if len(out.Data) > 0 {
		out.Data = bytes.Clone(out.Data)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	seq := b.commitLocked(out)
	if failed >= 0 {
		return 0 // the original event was dropped
	}
	return seq
}

func (b *Broker) commitLocked(e Event) uint64 {
	now := b.cfg.Now()
	b.seq++
	e.Seq, e.TS = b.seq, now
	if b.sideSet[e.Type] {
		r := b.side[e.Session]
		if r == nil {
			r = newRing(e.Session, b.cfg.SideMaxEvents, b.cfg.MaxBytes/16)
			b.side[e.Session] = r
		}
		r.push(e)
		e.side = true
	} else {
		r := b.rings[e.Session]
		if r == nil {
			r = newRing(e.Session, b.cfg.MaxEvents, b.cfg.MaxBytes)
			b.rings[e.Session] = r
		}
		r.push(e)
	}
	b.fanOutLocked(&e)
	if b.wake != nil {
		close(b.wake)
		b.wake = nil
	}
	b.reapLocked(now)
	return e.Seq
}

// Head returns the seq of the newest stored event (0 if none). A new consumer that wants only future
// events starts its cursor here.
func (b *Broker) Head() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

// ReadSince implements Bus; see Read.
func (b *Broker) ReadSince(f Filter, since uint64, limit int) (evs []Event, next uint64, gap *Gap) {
	p := b.Read(f, since, limit)
	return p.Events, p.Next, p.Gap
}

// Read returns matching events with seq > since, oldest first. limit <= 0 means DefaultReadLimit, and
// limit is capped at MaxReadLimit. Reads keep working after Close.
func (b *Broker) Read(f Filter, since uint64, limit int) Page {
	m := b.compile(f)
	limit = clampLimit(limit)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readLocked(&m, since, limit)
}

// Wait is the long-poll form of Read: it returns as soon as there is at least one matching event after
// since, or a gap to report. Events that do not match the filter do not end the wait. When ctx ends first
// it returns an empty page whose Next covers everything seen so far, together with ctx.Err(). When the bus
// is closed it returns ErrClosed.
func (b *Broker) Wait(ctx context.Context, f Filter, since uint64, limit int) (Page, error) {
	m := b.compile(f)
	limit = clampLimit(limit)
	hidden := 0
	for {
		b.mu.Lock()
		p := b.readLocked(&m, since, limit)
		hidden += p.Hidden
		p.Hidden = hidden
		if len(p.Events) > 0 || p.Gap != nil {
			b.mu.Unlock()
			return p, nil
		}
		if b.closed {
			b.mu.Unlock()
			return p, ErrClosed
		}
		since = p.Next
		if p.More {
			// The scan cap was hit with nothing matching yet: keep scanning, letting publishers in between.
			b.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return p, err
			}
			continue
		}
		if b.wake == nil {
			b.wake = make(chan struct{})
		}
		w := b.wake
		b.mu.Unlock()

		select {
		case <-w:
		case <-ctx.Done():
			return p, ctx.Err()
		}
	}
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return DefaultReadLimit
	}
	return min(limit, MaxReadLimit)
}

func (b *Broker) readLocked(m *matcher, since uint64, limit int) Page {
	b.reapLocked(b.cfg.Now())
	head := b.seq

	var sel []*ring
	if m.all {
		sel = make([]*ring, 0, len(b.rings))
		for _, r := range b.rings {
			sel = append(sel, r)
		}
		if m.side {
			for _, r := range b.side {
				sel = append(sel, r)
			}
		}
	} else {
		if r := b.rings[m.session]; r != nil {
			sel = []*ring{r}
		}
		if r := b.side[m.session]; r != nil && m.side {
			sel = append(sel, r)
		}
	}

	// A cursor from the future predates a daemon restart: start over and say so with a gap.
	reset := since > head
	if reset {
		since = 0
	}

	idx := make([]int, len(sel))
	var oldest uint64
	for i, r := range sel {
		idx[i] = r.search(since)
		if idx[i] < r.n {
			if s := r.at(idx[i]).Seq; oldest == 0 || s < oldest {
				oldest = s
			}
		}
	}

	var out []Event
	hidden := 0
	next, more, scanned := head, false, 0
	for {
		best := -1
		var bestSeq uint64
		for i, r := range sel {
			if idx[i] < r.n {
				if s := r.at(idx[i]).Seq; best < 0 || s < bestSeq {
					best, bestSeq = i, s
				}
			}
		}
		if best < 0 {
			break
		}
		if scanned == b.cfg.MaxScan {
			// Everything up to the previous event was examined; continue from there on the next read.
			more, next = true, bestSeq-1
			break
		}
		e := sel[best].at(idx[best])
		idx[best]++
		scanned++
		if !m.matchInRing(e) {
			continue
		}
		if m.stale(e) {
			hidden++
			continue
		}
		if len(out) == limit {
			more, next = true, out[len(out)-1].Seq
			break
		}
		out = append(out, *e)
	}
	if out == nil {
		out = []Event{}
	}

	var gap *Gap
	if d := b.droppedLocked(m, sel, since, next); d > 0 || reset {
		if oldest == 0 {
			oldest = head + 1
		}
		gap = &Gap{Oldest: oldest, Dropped: d}
	}
	for _, r := range sel {
		r.noteCursor(next)
	}
	return Page{Events: out, Next: next, More: more, Gap: gap, Hidden: hidden}
}

// droppedLocked counts events with seq in (since, next] lost from the rings the read covers, including
// released ones.
func (b *Broker) droppedLocked(m *matcher, sel []*ring, since, next uint64) uint64 {
	var d uint64
	for _, r := range sel {
		d += r.dropped(since, next)
	}
	for _, r := range b.dead {
		if m.all || r.session == m.session {
			d += r.dropped(since, next)
		}
	}
	for i := range b.compact {
		if t := &b.compact[i]; m.all || t.session == m.session {
			d += t.dropped(since, next)
		}
	}
	if m.all {
		d += b.ancient.dropped(since, next)
	}
	return d
}

// CloseSession marks a session's ring closed. It stays readable for Config.ClosedRetention, then its
// events are released; readers whose cursor still pointed into it get a Gap. Events published to a closed
// session are still stored but do not extend its life. Closing a session that has published nothing yet
// creates its (empty) ring already closing, so a late first event is released on the same schedule.
// Closing the daemon session ("") is ignored.
func (b *Broker) CloseSession(session string) {
	if session == DaemonSession {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.rings[session]
	if r == nil {
		r = newRing(session, b.cfg.MaxEvents, b.cfg.MaxBytes)
		b.rings[session] = r
	}
	if !r.closedAt.IsZero() {
		return
	}
	now := b.cfg.Now()
	r.closedAt = now
	deadline := now.Add(b.cfg.ClosedRetention)
	if b.closing == 0 || deadline.Before(b.nextReap) {
		b.nextReap = deadline
	}
	b.closing++
}

// OpenSession cancels a pending CloseSession, for example when a session with the same id is created again
// within the retention window. It is not needed for new sessions: rings are created on first publish.
func (b *Broker) OpenSession(session string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.rings[session]; r != nil && !r.closedAt.IsZero() {
		r.closedAt = time.Time{}
		b.closing--
	}
}

// reapLocked releases closed rings whose retention has passed. Reaping is lazy (it runs on publish and read),
// so the bus needs no background goroutine.
func (b *Broker) reapLocked(now time.Time) {
	if b.closing == 0 || now.Before(b.nextReap) {
		return
	}
	var next time.Time
	for id, r := range b.rings {
		if r.closedAt.IsZero() {
			continue
		}
		deadline := r.closedAt.Add(b.cfg.ClosedRetention)
		if now.Before(deadline) {
			if next.IsZero() || deadline.Before(next) {
				next = deadline
			}
			continue
		}
		delete(b.rings, id)
		delete(b.side, id)
		b.closing--
		if r.stored == 0 {
			continue // closed before it ever held an event: nothing to account for
		}
		r.evictAll()
		b.dead = append(b.dead, r)
	}
	b.nextReap = next
	if n := len(b.dead) - maxTombstones; n > 0 {
		for _, r := range b.dead[:n] {
			b.compact = append(b.compact, tomb{session: r.session, first: r.first, last: r.lastStored, count: r.stored})
		}
		clear(b.dead[:n])
		b.dead = append(b.dead[:0], b.dead[n:]...)
	}
	if n := len(b.compact) - maxCompact; n > 0 {
		for _, t := range b.compact[:n] {
			b.ancient.fold(t)
		}
		b.compact = append(b.compact[:0], b.compact[n:]...)
	}
}

// Close shuts the bus down: every subscription ends with ErrClosed, pending Waits return ErrClosed, and
// later publishes are ignored. Stored events stay readable. Close is idempotent.
func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for _, s := range b.subs {
		s.endLocked(ErrClosed)
	}
	clear(b.subs)
	b.subs = nil
	if b.wake != nil {
		close(b.wake)
		b.wake = nil
	}
}
