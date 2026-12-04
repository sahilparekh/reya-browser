package events

import (
	"sort"
	"time"
)

// eventOverhead approximates the fixed memory cost of one stored event (struct, slice and string headers),
// added to the variable-length fields when enforcing the byte cap.
const eventOverhead = 128

// maxMarks bounds each of the two eviction indexes kept per ring: the exact window of recent evictions
// and the thinned history of older ones.
const maxMarks = 1024

// cursorMarks is how many recently handed-out cursors each ring remembers exactly.
const cursorMarks = 128

func eventSize(e *Event) int64 {
	return int64(eventOverhead + len(e.Data) + len(e.Type) + len(e.Tab) + len(e.Session))
}

// mark records that cs(seq) == ord, where cs(x) is the number of events ever stored in a ring with seq <= x.
// Seqs are assigned in order, so cs(x) never changes once x has been assigned: a mark stays true forever.
type mark struct {
	seq uint64
	ord uint64
}

// ring is one session's bounded event buffer, ordered by seq. It grows on demand up to maxEvents and also
// evicts the oldest events while the total size exceeds maxBytes. The newest event is always kept, even
// when it alone is larger than maxBytes.
//
// Loss accounting: events are evicted oldest first, so the evicted events are exactly the first `evicted`
// events the ring ever stored, and the retained event at index i is the (evicted+i+1)-th. The number of
// events lost with seq in (a, b] is therefore min(cs(b), evicted) - min(cs(a), evicted). cs(x) is exact
// when x is at or after the oldest retained event, before the first event, or after the last one. Inside
// the evicted range it comes from marks: the last maxMarks evictions exactly (so cursors near the retention
// frontier, where readers that fell behind resume, are exact), older evictions in a history thinned by
// half each time it fills, and the last cursorMarks cursors this ring handed out, which keeps a reader
// passing back the Next it was given exact no matter how much was evicted since.
type ring struct {
	session   string
	buf       []Event // circular; len(buf) is the current capacity
	head      int     // index of the oldest event
	n         int     // number of stored events
	bytes     int64
	maxEvents int
	maxBytes  int64

	stored     uint64 // events ever stored
	evicted    uint64 // events evicted so far (always the oldest)
	first      uint64 // seq of the first event ever stored
	lastStored uint64 // seq of the newest event stored
	recent     []mark // the last maxMarks evictions, circular, oldest at rpos once full
	rpos       int
	stride     uint64 // spacing of the thinned history
	marks      []mark // older evictions, thinned, increasing seq
	cmarks     [cursorMarks]mark
	cn, cpos   int

	closedAt time.Time // zero while the session is open
}

func newRing(session string, maxEvents int, maxBytes int64) *ring {
	return &ring{session: session, maxEvents: maxEvents, maxBytes: maxBytes, stride: 1}
}

// at returns the i-th oldest stored event.
func (r *ring) at(i int) *Event {
	return &r.buf[(r.head+i)%len(r.buf)]
}

func (r *ring) oldestSeq() uint64 {
	if r.n == 0 {
		return 0
	}
	return r.at(0).Seq
}

func (r *ring) push(e Event) {
	if r.stored == 0 {
		r.first = e.Seq
	}
	r.stored++
	r.lastStored = e.Seq
	size := eventSize(&e)
	for r.n > 0 && (r.n >= r.maxEvents || r.bytes+size > r.maxBytes) {
		r.evictOldest()
	}
	if r.n == len(r.buf) {
		r.grow()
	}
	r.buf[(r.head+r.n)%len(r.buf)] = e
	r.n++
	r.bytes += size
}

func (r *ring) grow() {
	c := 2 * len(r.buf)
	if c < 16 {
		c = 16
	}
	if c > r.maxEvents {
		c = r.maxEvents
	}
	nb := make([]Event, c)
	for i := 0; i < r.n; i++ {
		nb[i] = *r.at(i)
	}
	r.buf, r.head = nb, 0
}

func (r *ring) evictOldest() {
	e := r.at(0)
	r.bytes -= eventSize(e)
	r.evicted++
	r.recordEviction(e.Seq)
	*e = Event{} // release the payload
	r.head = (r.head + 1) % len(r.buf)
	r.n--
}

func (r *ring) recordEviction(seq uint64) {
	m := mark{seq: seq, ord: r.evicted}
	if len(r.recent) < maxMarks {
		r.recent = append(r.recent, m)
		return
	}
	old := r.recent[r.rpos]
	r.recent[r.rpos] = m
	r.rpos = (r.rpos + 1) % maxMarks
	if old.ord%r.stride != 0 {
		return
	}
	r.marks = append(r.marks, old)
	if len(r.marks) > maxMarks {
		r.stride *= 2
		kept := r.marks[:0]
		for _, m := range r.marks {
			if m.ord%r.stride == 0 {
				kept = append(kept, m)
			}
		}
		clear(r.marks[len(kept):])
		r.marks = kept
	}
}

// evictAll empties the ring and frees its buffer, keeping the loss accounting so readers still get a gap.
func (r *ring) evictAll() {
	for r.n > 0 {
		r.evictOldest()
	}
	r.buf, r.head, r.bytes = nil, 0, 0
}

// search returns the index of the first stored event with Seq > since.
func (r *ring) search(since uint64) int {
	return sort.Search(r.n, func(i int) bool { return r.at(i).Seq > since })
}

// csBounds returns lo <= cs(x) <= hi; lo == hi means exact.
func (r *ring) csBounds(x uint64) (lo, hi uint64) {
	switch {
	case r.stored == 0 || x < r.first:
		return 0, 0
	case x >= r.lastStored:
		return r.stored, r.stored
	case r.n > 0 && x >= r.oldestSeq():
		v := r.evicted + uint64(r.search(x))
		return v, v
	}
	// x lies inside the evicted range.
	lo, hi = 1, r.evicted
	i := sort.Search(len(r.marks), func(i int) bool { return r.marks[i].seq > x })
	if i > 0 {
		lo = max(lo, r.marks[i-1].ord)
	}
	if i < len(r.marks) {
		hi = min(hi, r.marks[i].ord-1)
	}
	nr := len(r.recent)
	at := func(j int) mark { return r.recent[(r.rpos+j)%nr] }
	if nr > 0 {
		j := sort.Search(nr, func(j int) bool { return at(j).seq > x })
		if j > 0 {
			lo = max(lo, at(j-1).ord)
		}
		if j < nr {
			hi = min(hi, at(j).ord-1)
		}
	}
	for _, m := range r.cmarks[:r.cn] {
		if m.seq <= x {
			lo = max(lo, m.ord)
		}
		if m.seq >= x {
			hi = min(hi, m.ord)
		}
	}
	return lo, max(lo, hi)
}

// dropped returns how many events with seq in (a, b] this ring has evicted. It is exact whenever cs(a) and
// cs(b) are, and otherwise an upper bound.
func (r *ring) dropped(a, b uint64) uint64 {
	if r.evicted == 0 || b <= a {
		return 0
	}
	aLo, _ := r.csBounds(a)
	_, bHi := r.csBounds(b)
	lost := min(bHi, r.evicted)
	before := min(aLo, r.evicted)
	if lost <= before {
		return 0
	}
	return lost - before
}

// noteCursor remembers cs(x) for a cursor handed to a reader, so the loss count stays exact when the reader
// comes back with it after the events around it have been evicted.
func (r *ring) noteCursor(x uint64) {
	if r.stored == 0 || x < r.first {
		return
	}
	lo, hi := r.csBounds(x)
	if lo != hi {
		return
	}
	if r.cn > 0 {
		prev := r.cmarks[(r.cpos+cursorMarks-1)%cursorMarks]
		if prev.seq == x {
			return
		}
	}
	r.cmarks[r.cpos] = mark{seq: x, ord: lo}
	r.cpos = (r.cpos + 1) % cursorMarks
	r.cn = min(r.cn+1, cursorMarks)
}

// tomb is the compact remainder of a released ring: enough to report losses, exact for cursors outside
// its seq range and an upper bound for cursors inside it.
type tomb struct {
	session     string
	first, last uint64
	count       uint64
}

func (t *tomb) csBounds(x uint64) (lo, hi uint64) {
	switch {
	case t.count == 0 || x < t.first:
		return 0, 0
	case x >= t.last:
		return t.count, t.count
	}
	return 1, t.count
}

func (t *tomb) dropped(a, b uint64) uint64 {
	if b <= a {
		return 0
	}
	aLo, _ := t.csBounds(a)
	_, bHi := t.csBounds(b)
	if bHi <= aLo {
		return 0
	}
	return bHi - aLo
}

// fold merges another tomb into an aggregate covering several sessions.
func (t *tomb) fold(o tomb) {
	if o.count == 0 {
		return
	}
	if t.count == 0 || o.first < t.first {
		t.first = o.first
	}
	t.last = max(t.last, o.last)
	t.count += o.count
}
