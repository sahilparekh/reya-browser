package events

import (
	"testing"
	"time"
)

// Side events live in a ring of their own: a burst of them pushes no other event out, and only
// readers and subscribers that name them get them.
func TestSideTypes(t *testing.T) {
	now := time.Unix(1000, 0)
	b := New(Config{MaxEvents: 20, Side: []string{"action.done"}, SideMaxEvents: 5, ClosedRetention: time.Minute,
		Now: func() time.Time { return now }})
	all := b.Subscribe(Filter{Session: "s1"}, 100)
	named := b.Subscribe(Filter{Session: "s1", Types: []string{"action.*"}}, 100)
	for range 10 {
		b.Publish(Event{Session: "s1", Type: "tab.opened"})
	}
	for range 50 {
		b.Publish(Event{Session: "s1", Type: "action.done"})
	}
	pg := b.Read(Filter{Session: "s1"}, 0, 100)
	if len(pg.Events) != 10 || pg.Gap != nil {
		t.Fatalf("plain read: %d events, gap %+v", len(pg.Events), pg.Gap)
	}
	if pg := b.Read(Filter{Session: "s1", Types: []string{"*"}}, 0, 100); len(pg.Events) != 10 {
		t.Fatalf(`"*" read: %d events`, len(pg.Events))
	}
	pg = b.Read(Filter{Session: "s1", Types: []string{"action.done", "tab.*"}}, 0, 100)
	side := 0
	for _, e := range pg.Events {
		if e.Type == "action.done" {
			side++
		}
	}
	if side != 5 || len(pg.Events) != 15 || pg.Gap == nil || pg.Gap.Dropped != 45 {
		t.Fatalf("named read: %d side of %d, gap %+v", side, len(pg.Events), pg.Gap)
	}
	for i := 1; i < len(pg.Events); i++ {
		if pg.Events[i].Seq <= pg.Events[i-1].Seq {
			t.Fatal("events out of order")
		}
	}
	if pg := b.Read(Filter{Session: AllSessions, Types: []string{"action.done"}}, 0, 100); len(pg.Events) != 5 {
		t.Fatalf("all-sessions named read: %d", len(pg.Events))
	}
	if n := len(all.C()); n != 10 {
		t.Errorf("a subscriber that did not name the side type got %d events", n)
	}
	if n := len(named.C()); n != 50 {
		t.Errorf("a subscriber that named it got %d events", n)
	}
	b.CloseSession("s1")
	now = now.Add(2 * time.Minute)
	b.Read(Filter{Session: "s1"}, 0, 1)
	b.mu.Lock()
	left := len(b.side)
	b.mu.Unlock()
	if left != 0 {
		t.Errorf("the side ring outlived its session: %d", left)
	}
}
