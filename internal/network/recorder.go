package network

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Recorder captures and indexes one session's network traffic. All methods
// are safe for concurrent use.
type Recorder struct {
	cfg    Config
	lim    Limits
	red    Redactor
	masker Masker
	now    func() time.Time
	log    *slog.Logger

	ctx    context.Context // ends at Close; bounds body fetches and timers
	cancel context.CancelFunc
	wg     sync.WaitGroup

	bodies  *blobStore
	sessSem chan struct{}

	mu        sync.Mutex
	closed    bool
	seq       uint64 // update sequence; every change to an entry bumps it
	nextID    uint64
	entries   []*Entry // creation order; entries[head:] are live
	head      int
	byID      map[string]*Entry
	metaBytes int64
	flights   map[string]*flight  // CDP requestId → state, while active
	recent    boundedMap[*flight] // finished flights, for late ExtraInfo events
	orphans   boundedMap[*orphan] // ExtraInfo events that came before their request
	spoiled   uint64              // entries with Seq up to this are stale (settle)
	ruleTags  boundedMap[ruleTag] // interception results that came before their request
	msgs      map[string]*msgRing // entry id → WebSocket/EventSource messages
	msgBytes  int64
	targets   map[target.SessionID]*targetState
	navs      map[string]navMark // tab → last main-frame navigation
	pages     []pageMark         // main-frame navigations, for HAR pages
	waiters   map[*waiter]struct{}
	queued    int // eager body fetches waiting or running
	evictions evictionLog
	drops     dropReport
	st        counters
}

type navMark struct {
	seq   uint64
	start time.Time
	id    string
}

// pageMark is one main-frame navigation, with the page timings seen for it.
type pageMark struct {
	id            string // the document entry id
	tab           string
	start         time.Time
	t0            float64
	url           string
	onContentLoad float64 // ms after start; -1 unknown
	onLoad        float64
	private       bool   // the document entry is private (see Entry.Private)
	seq, stamp    uint64 // the document entry's Seq and stamp (see staleLocked)
}

type ruleTag struct {
	rule, do string
}

type targetState struct {
	t        Target
	tab      string
	where    func() []string // the places what the target does comes from (see AttachFrom)
	typ      string
	sem      chan struct{}
	remove   []func()
	detached bool
	// st is the clock's count read before the event the target is handling now was judged
	// (AttachFrom); what the handler creates or publishes carries it.
	st atomic.Uint64
	// lookups are the target's requests that are not captured (addressLookup).
	lookups lookupSet
}

// New returns a Recorder. Call Attach for each target of the session and
// Close when the session ends.
func New(cfg Config) *Recorder {
	lim := cfg.Limits.withDefaults()
	if cfg.BodyPolicy == "" {
		cfg.BodyPolicy = BodyAuto
	}
	red := cfg.Redactor
	if red == nil {
		red = NewRedactor(RedactRules{}, cfg.Masker)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Recorder{
		cfg: cfg, lim: lim, red: red, masker: cfg.Masker, now: now, log: log,
		ctx: ctx, cancel: cancel,
		bodies:   newBlobStore(lim.BodyMemBytes),
		sessSem:  make(chan struct{}, lim.BodyWorkersPerSession),
		byID:     map[string]*Entry{},
		flights:  map[string]*flight{},
		recent:   newBoundedMap[*flight](1024),
		orphans:  newOrphans(),
		ruleTags: newBoundedMap[ruleTag](1024),
		msgs:     map[string]*msgRing{},
		targets:  map[target.SessionID]*targetState{},
		navs:     map[string]navMark{},
		waiters:  map[*waiter]struct{}{},
		st:       newCounters(),
	}
}

// Close stops capture: handlers are removed, pending body fetches are
// cancelled and waited for, and pending Waits return. Stored data stays
// readable. Close is idempotent.
func (r *Recorder) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	var removes []func()
	for _, ts := range r.targets {
		removes = append(removes, ts.remove...)
		ts.remove = nil
	}
	for w := range r.waiters {
		w.signal()
	}
	if r.drops.timer != nil {
		r.drops.timer.Stop()
		r.drops.timer = nil
	}
	r.flushDropsLocked(true)
	r.mu.Unlock()
	for _, rm := range removes {
		rm()
	}
	r.cancel()
	r.wg.Wait()
}

// Head returns the current update cursor. An action boundary for
// scope=action is Head() taken before the action.
func (r *Recorder) Head() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

// Cursor formats an update sequence as a cursor ("n412").
func Cursor(seq uint64) string { return "n" + strconv.FormatUint(seq, 10) }

// NavStart returns the time and update cursor of tab's last main-frame
// navigation, for scoping other per-tab data (the console) the same way.
func (r *Recorder) NavStart(tab string) (time.Time, uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.navs[tab]
	return m.start, m.seq, ok
}

// RequestRef maps a CDP requestId to the entry id of its latest hop ("" if
// unknown), so console lines can link to requests.
func (r *Recorder) RequestRef(cdpRequestID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fl := r.flightLocked(cdpRequestID); fl != nil && len(fl.hops) > 0 {
		return fl.hops[len(fl.hops)-1].ID
	}
	return ""
}

// newEntryLocked creates an entry and makes room for it. stamp is the clock's count read before
// what the entry is made of was judged.
func (r *Recorder) newEntryLocked(stamp uint64) *Entry {
	r.nextID++
	private := r.cfg.Private != nil && r.cfg.Private()
	typing := !private && r.cfg.Typing != nil && r.cfg.Typing()
	e := &Entry{ID: "r" + strconv.FormatUint(r.nextID, 10), State: StatePending,
		Private: private || typing, typing: typing, stamp: stamp}
	r.entries = append(r.entries, e)
	r.byID[e.ID] = e
	r.seq++
	e.Seq, e.UpdSeq = r.seq, r.seq
	r.st.requests++
	return e
}

// touchLocked records a change to e: a new update sequence, accounting,
// eviction and waiter wake-ups.
func (r *Recorder) touchLocked(e *Entry) {
	if e.size != 0 { // not the first accounting right after creation
		r.seq++
		e.UpdSeq = r.seq
	}
	sz := entrySize(e)
	r.metaBytes += sz - e.size
	e.size = sz
	r.evictLocked()
	for w := range r.waiters {
		if e.UpdSeq > w.f.After && r.matchLocked(w.f, e) {
			w.signal()
		}
	}
	r.flushDropsLocked(false)
}

func entrySize(e *Entry) int64 {
	n := int64(512 + len(e.URL) + len(e.Initiator.URL) + len(e.Error) + len(e.StatusText) + len(e.Mime))
	for _, h := range e.ReqHeaders {
		n += int64(len(h.Name) + len(h.Value) + 32)
	}
	for _, h := range e.RespHeaders {
		n += int64(len(h.Name) + len(h.Value) + 32)
	}
	for _, f := range e.Initiator.Stack {
		n += int64(len(f.URL) + len(f.Function) + 32)
	}
	return n
}

// evictLocked drops the oldest entries while the caps are exceeded.
func (r *Recorder) evictLocked() {
	for len(r.entries)-r.head > r.lim.MaxEntries || (r.metaBytes > r.lim.MaxMetaBytes && len(r.entries)-r.head > 1) {
		e := r.entries[r.head]
		r.entries[r.head] = nil
		r.head++
		r.dropEntryLocked(e)
		r.evictions.add(e.UpdSeq)
		r.st.evicted++
		r.drops.entries++
	}
	if r.head > 1024 && r.head*2 > len(r.entries) {
		r.entries = slices.Clone(r.entries[r.head:])
		r.head = 0
	}
}

func (r *Recorder) dropEntryLocked(e *Entry) {
	delete(r.byID, e.ID)
	r.metaBytes -= e.size
	if m := r.msgs[e.ID]; m != nil {
		r.msgBytes -= m.bytes
		delete(r.msgs, e.ID)
	}
	if fl := r.flights[e.CDPRequestID]; fl != nil && fl.last() == e {
		delete(r.flights, e.CDPRequestID)
	}
	r.recent.delete(e.CDPRequestID)
}

// Clear drops every entry and stored body and returns how many entries were
// dropped. Requests still in flight are forgotten too.
func (r *Recorder) Clear() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.entries) - r.head
	r.entries, r.head = nil, 0
	r.byID = map[string]*Entry{}
	r.flights = map[string]*flight{}
	r.recent = newBoundedMap[*flight](1024)
	dropped := r.orphans.evicted
	r.orphans = newOrphans()
	r.orphans.evicted = dropped
	r.msgs = map[string]*msgRing{}
	r.msgBytes, r.metaBytes = 0, 0
	r.navs = map[string]navMark{}
	r.pages = nil
	r.evictions = evictionLog{}
	r.bodies.clear()
	r.st.cleared += uint64(n)
	return n
}

// publishLocked puts an event on the bus. Data must be small: ids, status,
// sizes, never headers or bodies. ts is the target whose event is being
// handled, or nil when none is: the event carries the stamp that handling
// began with.
func (r *Recorder) publishLocked(typ string, ts *targetState, tab string, data any) {
	if r.cfg.Bus == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	var stamp uint64
	if ts != nil {
		stamp = ts.st.Load()
	}
	r.cfg.Bus.Publish(events.Event{Session: r.cfg.Session, Tab: tab, Type: typ, Data: b, Stamp: stamp})
}

// staleLocked reports whether an entry was captured before the service learned a value it
// hides (Config.Known). Only the entry's stamp and order are read, never what it holds.
//
// The stamp is the count read before the event that made the entry was judged, so an entry
// made after a change began never passes as fresh. What is added to an entry later was judged
// later, and an entry that is fresh now has seen no change since it was made. One case is left:
// a part judged for another target before the entry existed and added after (the two targets'
// events are handled side by side). Every handler looks at the clock again when it is done,
// and if a change began meanwhile, every entry made so far is spoiled (settle).
func (r *Recorder) staleLocked(e *Entry) bool {
	return r.staleAtLocked(e.Seq, e.stamp)
}

func (r *Recorder) staleAtLocked(seq, stamp uint64) bool {
	return seq <= r.spoiled || !r.cfg.Known.Fresh(stamp)
}

// settle ends the handling of an event that began at stamp: if a value became known since,
// what the handler added may have been judged without it, and it cannot be told which entries
// it touched, so every entry there is stops being shown.
func (r *Recorder) settle(stamp uint64) {
	if r.cfg.Known.Fresh(stamp) {
		return
	}
	r.mu.Lock()
	r.spoiled = r.seq
	r.mu.Unlock()
}

// staleCountLocked counts the retained entries that are kept back only because they are stale.
func (r *Recorder) staleCountLocked() int {
	n := 0
	for _, e := range r.entries[r.head:] {
		if !e.Private && !e.Internal && r.staleLocked(e) {
			n++
		}
	}
	return n
}

// dropReport accumulates drops until they are published, at most once a
// second, as network.dropped.
type dropReport struct {
	entries, bodies, messages uint64
	events                    uint64 // shed by the connection's mailbox
	last                      time.Time
	timer                     *time.Timer // a deferred report is scheduled
}

func (r *Recorder) flushDropsLocked(force bool) {
	d := &r.drops
	if d.entries+d.bodies+d.messages+d.events == 0 {
		return
	}
	now := r.now()
	if !force && now.Sub(d.last) < time.Second {
		// Report the rest within the second even if nothing else happens.
		if d.timer == nil && !r.closed {
			wait := max(time.Second-now.Sub(d.last), 10*time.Millisecond)
			d.timer = time.AfterFunc(wait, func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.drops.timer = nil
				if !r.closed {
					r.flushDropsLocked(true)
				}
			})
		}
		return
	}
	r.publishLocked("network.dropped", nil, "", map[string]any{
		"count": d.entries + d.bodies + d.messages + d.events, "entries": d.entries, "bodies": d.bodies,
		"messages": d.messages, "events": d.events,
	})
	d.entries, d.bodies, d.messages, d.events, d.last = 0, 0, 0, 0, now
}

// onOverflow counts events the connection shed for one of our targets.
func (r *Recorder) onOverflow(n int) {
	if n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.st.eventsDropped += uint64(n)
	r.drops.events += uint64(n)
	r.flushDropsLocked(false)
}

// evictionLog remembers the update sequences of recently evicted entries,
// so a reader whose cursor they affect can be told how many it missed.
type evictionLog struct {
	ring      [8192]uint64
	n, next   int
	older     uint64 // evictions that fell out of the ring
	olderMax  uint64 // the largest update sequence among them
	newestUpd uint64
}

func (l *evictionLog) add(upd uint64) {
	if l.n == len(l.ring) {
		old := l.ring[l.next]
		l.older++
		l.olderMax = max(l.olderMax, old)
	} else {
		l.n++
	}
	l.ring[l.next] = upd
	l.next = (l.next + 1) % len(l.ring)
	l.newestUpd = max(l.newestUpd, upd)
}

// droppedAfter counts evicted entries whose last update is after cursor.
// It is exact while the cursor is newer than every eviction that left the
// ring, and an upper bound otherwise.
func (l *evictionLog) droppedAfter(cursor uint64) uint64 {
	if cursor >= l.newestUpd {
		return 0
	}
	var d uint64
	for i := 0; i < l.n; i++ {
		if l.ring[i] > cursor {
			d++
		}
	}
	if cursor < l.olderMax {
		d += l.older
	}
	return d
}

// boundedMap is a map that forgets its oldest keys past a count, and past
// a byte budget when one is set.
type boundedMap[V any] struct {
	m        map[string]bmItem[V]
	order    []string // insertion order; every key in m appears once
	max      int
	maxBytes int64
	bytes    int64
	evicted  uint64 // keys forgotten for space
}

type bmItem[V any] struct {
	v    V
	size int64
}

func newBoundedMap[V any](max int) boundedMap[V] {
	return boundedMap[V]{m: map[string]bmItem[V]{}, max: max}
}

// put stores v under k with no size.
func (b *boundedMap[V]) put(k string, v V) { b.putSized(k, v, 0) }

// putSized stores v under k, accounting size bytes against the budget; a
// key put again replaces its size.
func (b *boundedMap[V]) putSized(k string, v V, size int64) {
	if old, ok := b.m[k]; ok {
		b.bytes -= old.size
	} else {
		b.order = append(b.order, k)
	}
	b.m[k] = bmItem[V]{v: v, size: size}
	b.bytes += size
	for len(b.order) > 0 && (len(b.m) > b.max || b.maxBytes > 0 && b.bytes > b.maxBytes) {
		old := b.order[0]
		b.order = b.order[1:]
		b.bytes -= b.m[old].size
		delete(b.m, old)
		b.evicted++
	}
	if cap(b.order) > 4*b.max && len(b.order) < cap(b.order)/4 {
		b.order = slices.Clone(b.order)
	}
}

func (b *boundedMap[V]) get(k string) (V, bool) {
	it, ok := b.m[k]
	return it.v, ok
}

// delete removes k from the map and from the order list.
func (b *boundedMap[V]) delete(k string) {
	it, ok := b.m[k]
	if !ok {
		return
	}
	b.bytes -= it.size
	delete(b.m, k)
	if i := slices.Index(b.order, k); i >= 0 {
		b.order = slices.Delete(b.order, i, i+1)
	}
}

// maxOrphanBytes bounds the headers held for ExtraInfo events that arrived
// before their request.
const maxOrphanBytes = 4 << 20

func newOrphans() boundedMap[*orphan] {
	b := newBoundedMap[*orphan](1024)
	b.maxBytes = maxOrphanBytes
	return b
}

// waiter is one blocked Wait call.
type waiter struct {
	f  *Filter
	ch chan struct{}
}

func (w *waiter) signal() {
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// Wait is the long-poll form of List: it returns as soon as at least one
// entry matching f has changed after f.After (or a gap must be reported), or
// when ctx ends, with an empty result carrying the same cursor. It returns
// an error only for a closed recorder or too many concurrent waiters.
func (r *Recorder) Wait(ctx context.Context, f *Filter) (ListResult, error) {
	w := &waiter{f: f, ch: make(chan struct{}, 1)}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ListResult{}, closedErr()
	}
	if len(r.waiters) >= r.lim.MaxWaiters {
		r.mu.Unlock()
		return ListResult{}, action.New(CodeTooManyWaiters, "too many requests are already waiting on this session",
			"Wait for one of them to return, or use a shorter wait_ms.")
	}
	r.waiters[w] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.waiters, w)
		r.mu.Unlock()
	}()
	for {
		res := r.List(f)
		if len(res.Entries) > 0 || res.Gap != nil {
			return res, nil
		}
		r.mu.Lock()
		closed := r.closed
		r.mu.Unlock()
		if closed {
			return res, nil
		}
		select {
		case <-w.ch:
		case <-ctx.Done():
			res.Notes = append(res.Notes, "no matching request changed before the wait ended")
			return res, nil
		}
	}
}
