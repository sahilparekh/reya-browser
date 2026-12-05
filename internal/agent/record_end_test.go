package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A call that ends its session is logged in that session's log even when the session's recording
// has already been closed by the time the call is logged (the service ends it as soon as the
// session is gone, on its own goroutine). Here the handler waits for that before it returns, as a
// slow machine may.
func TestRecordingLogsTheCallThatEndsTheSession(t *testing.T) {
	r := startRigWith(t, nil)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	_, res := r.call("snapshot", `{}`)
	st := r.svc.Recordings()
	m, ok := st.Find(res.Session)
	if !ok {
		t.Fatal("no recording")
	}
	id := m.Session
	h := r.a.recordCalls("session", func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		out, err := r.a.session(ctx, c)
		deadline := time.Now().Add(30 * time.Second)
		for m, _ := st.Find(id); m.Ended == nil && time.Now().Before(deadline); m, _ = st.Find(id) {
			time.Sleep(50 * time.Millisecond)
		}
		return out, err
	})
	ctx, cancel := context.WithTimeout(r.ctx, 60*time.Second)
	defer cancel()
	out, err := h(ctx, &tools.Call{Tool: "session", Args: json.RawMessage(`{"action":"close"}`), Owner: "review:" + t.Name()})
	if err != nil || out == nil || out.IsError() {
		t.Fatalf("close: %+v %v", out, err)
	}
	if m, _ := st.Find(id); m.Ended == nil {
		t.Fatal("the recording did not end")
	}
	pg, err := st.Read(id, record.Query{Last: 1})
	if err != nil || len(pg.Entries) != 1 || pg.Entries[0].Tool != "session" || pg.Entries[0].Action != "close" {
		t.Errorf("the close is not the last entry of the session's log: %+v %v", pg.Entries, err)
	}
}
