package events

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// Events published before the service learned a value are passed over by an agent's reader,
// whatever they hold, and counted; the operator's reader (Filter.Stale) still gets them.
func TestEventsFromBeforeAChangeAreNotRead(t *testing.T) {
	known := epoch.New()
	b := New(Config{Known: known})
	defer b.Close()
	b.Publish(Event{Session: "s", Type: "network.request", Data: json.RawMessage(`{"url":"https://a.test/?g=1+2+3"}`)}) // 1
	b.Publish(Event{Session: "s", Type: "tab.opened", Data: json.RawMessage(`{"tab":"t1"}`)})                           // 2
	b.Publish(Event{Session: "x", Type: "tab.opened"})                                                                  // 3, another session

	if p := b.Read(Filter{Session: "s"}, 0, 0); !slices.Equal(seqs(p.Events), []uint64{1, 2}) || p.Hidden != 0 {
		t.Fatalf("before any change: events %v, hidden %d", seqs(p.Events), p.Hidden)
	}

	known.Begin()()
	b.Publish(Event{Session: "s", Type: "tab.opened", Data: json.RawMessage(`{"tab":"t2"}`)}) // 4

	p := b.Read(Filter{Session: "s"}, 0, 0)
	if !slices.Equal(seqs(p.Events), []uint64{4}) || p.Hidden != 2 || p.Next != 4 {
		t.Fatalf("after a change: events %v, hidden %d, next %d; want [4], 2, 4", seqs(p.Events), p.Hidden, p.Next)
	}
	// Only events the filter matched are counted: the count is of this reader's own events.
	if p := b.Read(Filter{Session: "s", Types: []string{"network.*"}}, 0, 0); len(p.Events) != 0 || p.Hidden != 1 {
		t.Fatalf("after a change, by type: events %v, hidden %d; want none, 1", seqs(p.Events), p.Hidden)
	}
	// The cursor read is the same.
	if evs, next, _ := b.ReadSince(Filter{Session: "s"}, 0, 0); !slices.Equal(seqs(evs), []uint64{4}) || next != 4 {
		t.Fatalf("ReadSince after a change: %v next %d", seqs(evs), next)
	}
	// The operator's reader sees all of it.
	if p := b.Read(Filter{Session: "s", Stale: true}, 0, 0); !slices.Equal(seqs(p.Events), []uint64{1, 2, 4}) || p.Hidden != 0 {
		t.Fatalf("the operator's read: events %v, hidden %d", seqs(p.Events), p.Hidden)
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "stamp") || strings.Contains(string(raw), "a.test") {
		t.Fatalf("a page for an agent carries a stamp or an event from before the change: %s", raw)
	}

	// A bus without a clock stamps nothing and reads everything, as before.
	plain := New(Config{})
	defer plain.Close()
	plain.Publish(Event{Session: "s", Type: "a"})
	plain.Publish(Event{Session: "s", Type: "b", Stamp: 7})
	if p := plain.Read(Filter{Session: "s"}, 0, 0); len(p.Events) != 2 || p.Hidden != 0 {
		t.Fatalf("without a clock: events %v, hidden %d", seqs(p.Events), p.Hidden)
	}
}

// An event is stamped as it comes in, before a transformer masks it; a publisher that judged
// the event itself earlier passes the count it read then, and a count from the future is not
// believed.
func TestEventStampIsReadBeforeMasking(t *testing.T) {
	known := epoch.New()
	b := New(Config{Known: known})
	defer b.Close()
	// The transformer stands for the mask: it learns the value while the event is in its hands.
	b.AddTransformer(func(e Event) (Event, bool) {
		if e.Type == "during" {
			known.Begin()()
		}
		e.Stamp = known.Now() // a transformer cannot refresh a stamp
		return e, true
	})
	b.Publish(Event{Session: "s", Type: "during"})                     // 1: stamped before the change
	old := known.Now() - 2                                             // the count before that change
	b.Publish(Event{Session: "s", Type: "judged-earlier", Stamp: old}) // 2: the publisher's own older stamp
	b.Publish(Event{Session: "s", Type: "future", Stamp: 1 << 40})     // 3: clamped to now
	b.Publish(Event{Session: "s", Type: "plain"})                      // 4
	p := b.Read(Filter{Session: "s"}, 0, 0)
	var types []string
	for _, e := range p.Events {
		types = append(types, e.Type)
	}
	if !slices.Equal(types, []string{"future", "plain"}) || p.Hidden != 2 {
		t.Fatalf("read %v, hidden %d; want [future plain], 2", types, p.Hidden)
	}
}

// A subscriber for agents is not sent an event whose stamp is already old when it is published
// (its publisher judged it before a change), nor is a waiting reader; the operator's is.
func TestStaleEventsAreNotFannedOut(t *testing.T) {
	known := epoch.New()
	b := New(Config{Known: known})
	defer b.Close()
	agent := b.Subscribe(Filter{Session: "s"}, 8)
	defer agent.Close()
	operator := b.Subscribe(Filter{Session: "s", Stale: true}, 8)
	defer operator.Close()

	old := known.Now()
	known.Begin()()
	b.Publish(Event{Session: "s", Type: "judged-earlier", Stamp: old}) // 1
	b.Publish(Event{Session: "s", Type: "plain"})                      // 2

	if e := <-agent.C(); e.Seq != 2 {
		t.Fatalf("the agent's subscription got event %d (%s) first, want 2", e.Seq, e.Type)
	}
	if e := <-operator.C(); e.Seq != 1 {
		t.Fatalf("the operator's subscription got event %d first, want 1", e.Seq)
	}
	p, err := b.Wait(t.Context(), Filter{Session: "s"}, 0, 0)
	if err != nil || !slices.Equal(seqs(p.Events), []uint64{2}) || p.Hidden != 1 {
		t.Fatalf("Wait = %v, hidden %d, err %v; want [2], 1", seqs(p.Events), p.Hidden, err)
	}
}
