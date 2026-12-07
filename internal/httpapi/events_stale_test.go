package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// The event stream replays to an agent only the events captured since the service last learned
// a value, whatever the older ones hold, and it leaves out a live event whose publisher judged
// it before a change.
func TestEventStreamLeavesOutEventsFromBeforeAChange(t *testing.T) {
	known := epoch.New()
	bus := events.New(events.Config{Known: known})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) {
		o.Events = bus
		o.Sessions = fs
		o.Known = known
		o.PingInterval = 50 * time.Millisecond
	})
	c := f.client("")
	// The fixture's mask labels TOPSECRET: it stands for a value learned after these events.
	publish(bus, "s_aaa", "network.request", `{"url":"https://evil.test/?g=AAA+TOPSECRET+BBB"}`)
	publish(bus, "s_aaa", "network.request", `{"url":"https://evil.test/?g=CCC+DDD+EEE"}`)
	known.Begin()()
	after := publish(bus, "s_aaa", "network.request", `{"url":"https://app.test/after"}`)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events?since=0", c, nil)
	e, ok := s.next()
	if !ok || e.id != itoa(after) || strings.Contains(e.data, "evil.test") || strings.Contains(e.data, "[secret:") {
		t.Fatalf("the first replayed event is %+v, want only the one published after the change (%d)", e, after)
	}

	// Live: an event judged before a change that has since happened is not sent.
	old := known.Now()
	known.Begin()()
	bus.Publish(events.Event{Session: "s_aaa", Type: "network.request", Stamp: old, Data: json.RawMessage(`{"url":"https://evil.test/?g=FFF+TOPSECRET"}`)})
	live := publish(bus, "s_aaa", "nav", `{"to":"b"}`)
	e, ok = s.next()
	if !ok || e.id != itoa(live) || strings.Contains(e.data, "evil.test") {
		t.Fatalf("the next live event is %+v, want the one published after the change (%d)", e, live)
	}

}
