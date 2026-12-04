package network

import (
	"slices"
	"strconv"
)

type counters struct {
	requests, finished, failed  uint64
	aborted, downloads          uint64
	eventsDropped               uint64
	evicted, cleared            uint64
	byType                      map[string]uint64
	wireBytes, bodyBytes        int64
	durations                   durationRing
	bodiesStored, bodiesSkipped uint64
	messagesDropped             uint64
	sockets                     uint64
	framesSent, framesRecv      uint64
	intercepted                 map[string]uint64 // by action
}

func newCounters() counters {
	return counters{byType: map[string]uint64{}, intercepted: map[string]uint64{}}
}

// durationRing keeps the most recent request durations for percentiles.
type durationRing struct {
	v    [4096]float64
	n, i int
}

func (d *durationRing) add(ms float64) {
	if ms < 0 {
		return
	}
	d.v[d.i] = ms
	d.i = (d.i + 1) % len(d.v)
	if d.n < len(d.v) {
		d.n++
	}
}

func (d *durationRing) percentiles() (p50, p95, mx int64) {
	if d.n == 0 {
		return 0, 0, 0
	}
	s := slices.Clone(d.v[:d.n])
	slices.Sort(s)
	at := func(p float64) int64 {
		i := int(p*float64(len(s)-1) + 0.5)
		return int64(s[i])
	}
	return at(0.50), at(0.95), int64(s[len(s)-1])
}

// Stats are a session's network counters. Requests, ByType, Failed and the
// byte counts are cumulative since capture started; Status counts the
// retained entries; Duration covers the last 4096 finished requests.
type Stats struct {
	Requests  uint64            `json:"requests"`
	ByType    map[string]uint64 `json:"by_type"`
	Failed    uint64            `json:"failed"`
	Aborted   uint64            `json:"aborted"`   // cancelled, not failed
	Downloads uint64            `json:"downloads"` // responses that became downloads
	Status    map[string]int    `json:"status"`
	WireBytes int64             `json:"wire_bytes"`
	BodyBytes int64             `json:"body_bytes"`
	Inflight  int               `json:"inflight"`
	Duration  DurationStats     `json:"duration_ms"`
	WS        WSStats           `json:"ws"`
	Store     StoreStats        `json:"store"`
	Intercept map[string]uint64 `json:"intercept,omitempty"`
}

// DurationStats are request duration percentiles in milliseconds.
type DurationStats struct {
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	Max int64 `json:"max"`
}

// WSStats count WebSocket traffic.
type WSStats struct {
	Sockets    uint64 `json:"sockets"`
	FramesSent uint64 `json:"frames_sent"`
	FramesRecv uint64 `json:"frames_recv"`
}

// StoreStats describe retention and every kind of drop.
type StoreStats struct {
	Entries         int    `json:"entries"`
	MetaBytes       int64  `json:"meta_bytes"`
	Evicted         uint64 `json:"evicted"`
	Cleared         uint64 `json:"cleared"`
	BodiesStored    uint64 `json:"bodies_stored"`
	BodiesInMemory  int    `json:"bodies_in_memory"`
	BodiesMemBytes  int64  `json:"bodies_mem_bytes"`
	BodiesEvicted   uint64 `json:"bodies_evicted"`
	BodiesSkipped   uint64 `json:"bodies_skipped"`
	MessagesStored  int    `json:"messages_stored"`
	MessageBytes    int64  `json:"message_bytes"`
	MessagesDropped uint64 `json:"messages_dropped"`
	// OrphansDropped counts early ExtraInfo events forgotten for space
	// before their request arrived; those requests lack raw headers.
	OrphansDropped uint64 `json:"orphans_dropped"`
	// EventsDropped counts browser events the connection shed for the
	// attached targets (any domain) before capture saw them; entries may be
	// incomplete when it is not zero.
	EventsDropped uint64 `json:"events_dropped"`
}

// Stats returns the counters.
func (r *Recorder) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Stats{
		Requests: r.st.requests, Failed: r.st.failed, Aborted: r.st.aborted, Downloads: r.st.downloads,
		ByType: map[string]uint64{}, Status: map[string]int{},
		WireBytes: r.st.wireBytes, BodyBytes: r.st.bodyBytes,
		WS: WSStats{Sockets: r.st.sockets, FramesSent: r.st.framesSent, FramesRecv: r.st.framesRecv},
	}
	for k, v := range r.st.byType {
		s.ByType[k] = v
	}
	if len(r.st.intercepted) > 0 {
		s.Intercept = map[string]uint64{}
		for k, v := range r.st.intercepted {
			s.Intercept[k] = v
		}
	}
	s.Duration.P50, s.Duration.P95, s.Duration.Max = r.st.durations.percentiles()
	msgs := 0
	for _, m := range r.msgs {
		msgs += m.len()
	}
	for _, e := range r.entries[r.head:] {
		if e.State == StatePending {
			s.Inflight++
		}
		if e.Status >= 100 && e.Status < 600 {
			s.Status[strconv.Itoa(e.Status/100)+"xx"]++
		}
	}
	n, b, ev := r.bodies.stats()
	s.Store = StoreStats{
		Entries: len(r.entries) - r.head, MetaBytes: r.metaBytes, Evicted: r.st.evicted, Cleared: r.st.cleared,
		BodiesStored: r.st.bodiesStored, BodiesInMemory: n, BodiesMemBytes: b, BodiesEvicted: ev,
		BodiesSkipped: r.st.bodiesSkipped, MessagesStored: msgs, MessageBytes: r.msgBytes,
		MessagesDropped: r.st.messagesDropped, OrphansDropped: r.orphans.evicted,
		EventsDropped: r.st.eventsDropped,
	}
	return s
}
