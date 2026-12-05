package runtime

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/events"
)

// A wall is in the session's event log the moment it is reported (publishing is synchronous,
// through the service's transformers), and the seq it is reported with finds it however much
// the browser logged before it. A plain read from the start pages through the oldest events
// first: with more than a page of them ahead of the wall, the first page does not reach it,
// which is why the agent is given the seq.
func TestWallEventIsStoredBeforeReportReturns(t *testing.T) {
	svc, _, _, _ := review10Service(t)
	const sess = "s_wall"
	for range 150 {
		svc.bus.Publish(events.Event{Session: sess, Tab: "t1", Type: "network.request", Data: []byte(`{"url":"https://app.test/x"}`)})
	}
	seq := (&Browser{rt: &Session{svc: svc, id: sess}}).ReportWall("t1", map[string]any{"kind": "captcha"})
	if seq == 0 {
		t.Fatal("the wall was not stored")
	}
	first := svc.bus.Read(events.Filter{Session: sess}, 0, 100)
	if !first.More || len(first.Events) != 100 || first.Events[99].Seq >= seq {
		t.Fatalf("first page: %d events, more %v", len(first.Events), first.More)
	}
	from := svc.bus.Read(events.Filter{Session: sess}, seq-1, 100)
	if len(from.Events) != 1 || from.Events[0].Seq != seq || from.Events[0].Type != EventWall || from.Events[0].Private {
		t.Errorf("read from the reported seq: %+v", from.Events)
	}
	walls := svc.bus.Read(events.Filter{Session: sess, Types: []string{EventWall}}, 0, 100)
	if len(walls.Events) != 1 || walls.Events[0].Seq != seq {
		t.Errorf("read of walls only: %+v", walls.Events)
	}
}
