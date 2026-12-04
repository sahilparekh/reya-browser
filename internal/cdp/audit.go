package cdp

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

// DefaultAuditEntries is the number of recent entries an AuditLog keeps when
// NewAuditLog is given no capacity.
const DefaultAuditEntries = 4096

// AuditEntry records one call: sent (allowed, granted or warned) or denied.
type AuditEntry struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"ts"`
	SessionID   string    `json:"session_id,omitempty"`
	TargetType  string    `json:"target_type,omitempty"`
	Method      string    `json:"method"`
	Verdict     Verdict   `json:"verdict"`
	Rule        string    `json:"rule,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Grant       GrantKind `json:"grant,omitempty"`
	GrantReason string    `json:"grant_reason,omitempty"`
	// WriteFailed marks a call that was recorded as sent but whose write to
	// the browser failed (the connection then closed). Sent calls are
	// recorded just before the write, so an entry may exist for a call
	// that never reached the browser, never the other way round.
	WriteFailed bool `json:"write_failed,omitempty"`
}

// MethodCount is the number of calls of one method with one verdict.
type MethodCount struct {
	Method  string  `json:"method"`
	Verdict Verdict `json:"verdict"`
	Count   uint64  `json:"count"`
}

// AuditLog keeps the most recent calls a connection made, plus a total per
// method and verdict since it was created. Memory is bounded: the entry ring
// has a fixed capacity, and the totals have one slot per distinct method and
// verdict. Tests and the doctor command read it to prove that no banned
// method was sent. It is safe for concurrent use.
type AuditLog struct {
	mu     sync.Mutex
	ring   []AuditEntry
	next   int // index of the slot the next entry goes to
	full   bool
	seq    uint64
	counts map[MethodCount]uint64 // key has Count == 0
}

// NewAuditLog returns a log that keeps the last capacity entries
// (DefaultAuditEntries if capacity <= 0).
func NewAuditLog(capacity int) *AuditLog {
	if capacity <= 0 {
		capacity = DefaultAuditEntries
	}
	return &AuditLog{ring: make([]AuditEntry, capacity), counts: map[MethodCount]uint64{}}
}

// Record adds an entry and returns its Seq. It assigns Seq, and Time when it
// is zero.
func (l *AuditLog) Record(e AuditEntry) uint64 {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	l.mu.Lock()
	l.seq++
	e.Seq = l.seq
	l.ring[l.next] = e
	l.next++
	if l.next == len(l.ring) {
		l.next, l.full = 0, true
	}
	l.counts[MethodCount{Method: e.Method, Verdict: e.Verdict}]++
	l.mu.Unlock()
	return e.Seq
}

// markWriteFailed sets WriteFailed on the entry with seq, if it is still
// retained.
func (l *AuditLog) markWriteFailed(seq uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.ring {
		if l.ring[i].Seq == seq {
			l.ring[i].WriteFailed = true
			return
		}
	}
}

// Entries returns the retained entries, oldest first.
func (l *AuditLog) Entries() []AuditEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.full {
		return slices.Clone(l.ring[:l.next])
	}
	return append(slices.Clone(l.ring[l.next:]), l.ring[:l.next]...)
}

// Counts returns the totals per method and verdict since the log was
// created, sorted by method, then verdict.
func (l *AuditLog) Counts() []MethodCount {
	l.mu.Lock()
	out := make([]MethodCount, 0, len(l.counts))
	for k, n := range l.counts {
		k.Count = n
		out = append(out, k)
	}
	l.mu.Unlock()
	slices.SortFunc(out, func(a, b MethodCount) int {
		return cmp.Or(cmp.Compare(a.Method, b.Method), cmp.Compare(a.Verdict, b.Verdict))
	})
	return out
}

// Count returns how many calls of method got verdict v.
func (l *AuditLog) Count(method string, v Verdict) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[MethodCount{Method: method, Verdict: v}]
}

// Sent returns how many calls of method were written to the browser
// (allowed, granted or warned).
func (l *AuditLog) Sent(method string) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var n uint64
	for _, v := range []Verdict{VerdictAllowed, VerdictGranted, VerdictWarned} {
		n += l.counts[MethodCount{Method: method, Verdict: v}]
	}
	return n
}
