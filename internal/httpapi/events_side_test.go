package httpapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// TestEventStreamSideTypes pins what an SSE stream does with action.done, a side type (kept in
// a ring of its own so it never pushes other events out): the stream reads the session's events
// through a filter that names no type, which leaves side types out, so a stream never carries
// action.done, even with types=action.done. The events tool (and POST /v1/events), which read
// with the caller's types, do. The documentation says so (observability.md, recording.md).
func TestEventStreamSideTypes(t *testing.T) {
	bus := events.New(events.Config{Side: []string{record.EventActionDone}})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) {
		o.Events = bus
		o.Sessions = fs
		o.PingInterval = 50 * time.Millisecond
	})
	c := f.client("")
	publish(bus, "s_aaa", record.EventActionDone, `{"tool":"click"}`)
	publish(bus, "s_aaa", "nav", `{"to":"a"}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, q := range []string{"since=0&types=action.done,nav", "since=0"} {
		st := openStream(t, f, ctx, "/v1/sessions/work/events?"+q, c, nil)
		e, ok := st.next()
		if !ok || strings.Contains(e.data, "action.done") || !strings.Contains(e.data, `"to":"a"`) {
			t.Fatalf("%s: replayed %+v", q, e)
		}
		publish(bus, "s_aaa", record.EventActionDone, `{"tool":"fill"}`)
		publish(bus, "s_aaa", "nav", `{"to":"b"}`)
		e, _ = st.next()
		if strings.Contains(e.data, "action.done") || !strings.Contains(e.data, `"to":"b"`) {
			t.Fatalf("%s: live %+v", q, e)
		}
	}
	// The bus itself gives action.done to a reader that names it.
	evs, _, _ := bus.ReadSince(events.Filter{Session: "s_aaa", Types: []string{record.EventActionDone}}, 0, 10)
	if len(evs) == 0 {
		t.Fatal("a reader naming action.done got none")
	}
}
