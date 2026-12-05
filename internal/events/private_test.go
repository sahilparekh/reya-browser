package events

import "testing"

// Events captured under a private pause reach only readers that ask for them (the operator).
func TestPrivateEventsNeedThePrivateFilter(t *testing.T) {
	b := New(Config{})
	defer b.Close()
	b.Publish(Event{Session: "s_a", Type: "tab.navigated"})
	b.Publish(Event{Session: "s_a", Type: "tab.navigated", Private: true})
	sub := b.Subscribe(Filter{Session: "s_a"}, 8)
	defer sub.Close()
	b.Publish(Event{Session: "s_a", Type: "console.error", Private: true})
	b.Publish(Event{Session: "s_a", Type: "console.error"})
	if p := b.Read(Filter{Session: "s_a"}, 0, 0); len(p.Events) != 2 {
		t.Errorf("agent history holds %d events, want the 2 public ones", len(p.Events))
	}
	if p := b.Read(Filter{Session: "s_a", Private: true}, 0, 0); len(p.Events) != 4 {
		t.Errorf("operator history holds %d events, want 4", len(p.Events))
	}
	if e := <-sub.C(); e.Private {
		t.Errorf("a subscription without Private got %+v", e)
	}
}
