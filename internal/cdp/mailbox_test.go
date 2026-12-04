package cdp

import (
	"fmt"
	"testing"
)

// Past the soft cap the mailbox sheds the oldest non-critical events and
// keeps the Target, Inspector and Page.frame* families, in order.
func TestMailboxShedsOldestNonCritical(t *testing.T) {
	var m mailbox
	m.init()
	critical := []string{"Target.attachedToTarget", "Page.frameNavigated", "Inspector.targetCrashed"}
	shed := 0
	for i := range 100 {
		method := fmt.Sprintf("Network.e%03d", i)
		if i%10 == 0 {
			method = critical[(i/10)%len(critical)]
		}
		_, n, overflow := m.put(Event{Method: method}, 50, 1<<30)
		if overflow {
			t.Fatal("hard cap reported while non-critical events could be shed")
		}
		shed += n
	}
	if shed == 0 {
		t.Fatal("nothing was shed")
	}
	if len(m.q) > 50 {
		t.Fatalf("queue holds %d events, cap 50", len(m.q))
	}
	if shed+len(m.q) != 100 {
		t.Fatalf("shed %d + kept %d != 100", shed, len(m.q))
	}
	nCritical := 0
	last := ""
	for _, ev := range m.q {
		if isCritical(ev.Method) {
			nCritical++
		}
		last = ev.Method
	}
	if nCritical != 10 {
		t.Fatalf("kept %d critical events, want all 10", nCritical)
	}
	// The newest event is always kept.
	if last != "Network.e099" {
		t.Fatalf("newest event lost; last is %s", last)
	}
	// Byte accounting stays consistent with the queue.
	want := 0
	for i := range m.q {
		want += eventSize(&m.q[i])
	}
	if m.bytes != want {
		t.Fatalf("bytes = %d, queue holds %d", m.bytes, want)
	}
}

func TestMailboxShedsByBytes(t *testing.T) {
	var m mailbox
	m.init()
	big := make([]byte, 1000)
	shed := 0
	for range 20 {
		_, n, _ := m.put(Event{Method: "Network.dataReceived", Params: big}, 1_000_000, 10_000)
		shed += n
	}
	if shed == 0 || m.bytes > 10_000 {
		t.Fatalf("shed %d, bytes %d", shed, m.bytes)
	}
}

func TestMailboxCloseDrainsThenEnds(t *testing.T) {
	var m mailbox
	m.init()
	m.put(Event{Method: "A.a"}, 10, 1<<20)
	m.close(ErrSessionDetached)
	m.put(Event{Method: "A.late"}, 10, 1<<20) // refused after close
	batch, err := m.take()
	if len(batch) != 1 || err != nil {
		t.Fatalf("first take: %v %v", batch, err)
	}
	m.recycle(batch)
	batch, err = m.take()
	if batch != nil || err != ErrSessionDetached {
		t.Fatalf("second take: %v %v", batch, err)
	}
}

func TestAuditLogRing(t *testing.T) {
	l := NewAuditLog(3)
	for i, m := range []string{"A.a", "A.b", "A.c", "A.d", "A.a"} {
		v := VerdictAllowed
		if i == 3 {
			v = VerdictDenied
		}
		l.Record(AuditEntry{Method: m, Verdict: v})
	}
	e := l.Entries()
	if len(e) != 3 || e[0].Method != "A.c" || e[2].Method != "A.a" || e[2].Seq != 5 || e[0].Time.IsZero() {
		t.Fatalf("entries: %+v", e)
	}
	if l.Count("A.a", VerdictAllowed) != 2 || l.Sent("A.d") != 0 || l.Count("A.d", VerdictDenied) != 1 {
		t.Fatalf("counts: %+v", l.Counts())
	}
	c := l.Counts()
	if len(c) != 4 || c[0].Method != "A.a" || c[3].Method != "A.d" {
		t.Fatalf("Counts() not sorted: %+v", c)
	}
}

// A held mailbox queues events but hands out nothing until released (or
// closed); then everything comes out in order.
func TestMailboxHeldUntilRelease(t *testing.T) {
	var m mailbox
	m.init()
	m.held = true
	m.put(Event{Method: "A.one"}, 10, 1<<20)
	got := make(chan []Event, 1)
	go func() { b, _ := m.take(); got <- b }()
	m.put(Event{Method: "A.two"}, 10, 1<<20)
	select {
	case b := <-got:
		t.Fatalf("held mailbox handed out %v", b)
	default:
	}
	m.release()
	b := <-got
	if len(b) == 0 || b[0].Method != "A.one" {
		t.Fatalf("after release: %v", b)
	}
}

// Critical events are never shed; past the hard cap put reports overflow.
func TestMailboxHardCap(t *testing.T) {
	var m mailbox
	m.init()
	overflowAt := -1
	for i := range 30 {
		_, shed, overflow := m.put(Event{Method: "Target.targetInfoChanged"}, 10, 1<<30)
		if shed != 0 {
			t.Fatal("a critical event was shed")
		}
		if overflow && overflowAt < 0 {
			overflowAt = i
		}
	}
	if overflowAt != 2*10 { // the 21st event passes 2x the soft cap
		t.Fatalf("overflow first reported at event %d", overflowAt)
	}
}
