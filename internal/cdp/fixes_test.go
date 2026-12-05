package cdp_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// A target attached with waitingForDebugger=false whose first event follows
// immediately: a handler that the parent's attachedToTarget handler registers
// on the new session sees that first event.
func TestNewSessionFirstEventNotLost(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := testCtx(t)
	type seen struct{ session, method string }
	events := make(chan seen, 128)
	conn.Browser().OnEvent(target.AttachedToTarget.Method, func(ev cdp.Event) {
		var p struct {
			SessionID target.SessionID `json:"sessionId"`
		}
		_ = jsonv2.Unmarshal(ev.Params, &p)
		if child := conn.Session(p.SessionID); child != nil {
			child.OnEvent(cdp.AllEvents, func(ev cdp.Event) { events <- seen{string(ev.SessionID), ev.Method} })
		}
	})
	for i := range 50 { // repeat: the race this guards against is timing-dependent
		sid := target.SessionID(fmt.Sprintf("N%02d", i))
		if err := fake.Emit("", target.AttachedToTarget.Method, map[string]any{
			"sessionId":          sid,
			"targetInfo":         map[string]any{"targetId": "T" + string(sid), "type": "page"},
			"waitingForDebugger": false,
		}); err != nil {
			t.Fatal(err)
		}
		if err := fake.Emit(sid, "Page.frameStartedLoading", map[string]any{"frameId": "F"}); err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-events:
			if e.session != string(sid) || e.method != "Page.frameStartedLoading" {
				t.Fatalf("run %d: first event seen: %+v", i, e)
			}
		case <-ctx.Done():
			t.Fatalf("run %d: the new session's first event was lost", i)
		}
	}
}

// Close may be called directly from an event handler: it ends the
// connection, returns without waiting for its own dispatcher, and every
// goroutine still stops.
func TestCloseFromEventHandler(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	returned := make(chan struct{})
	conn.Browser().OnEvent("Test.close", func(cdp.Event) {
		_ = conn.Close()
		close(returned)
	})
	_ = fake.Emit("", "Test.close", nil)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from a handler did not return")
	}
	<-conn.Done()
}

// Close from OnNotice (on cdp.disconnected) returns and leaks nothing.
func TestCloseFromOnNoticeReturns(t *testing.T) {
	cdp.CheckNoLeaks(t)
	fake := cdptest.New(cdptest.Options{})
	t.Cleanup(fake.Close)
	closed := make(chan struct{})
	var conn *cdp.Conn
	ready := make(chan struct{})
	conn = cdp.NewConn(fake.Transport(), cdp.Options{OnNotice: func(n cdp.Notice) {
		if n.Type == cdp.NoticeDisconnected {
			<-ready
			_ = conn.Close()
			close(closed)
		}
	}})
	close(ready)
	fake.Disconnect()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from OnNotice did not return")
	}
}

// The remove func returned by OnEvent waits for a run of the handler in
// progress, so after it returns the handler is neither running nor called.
func TestRemoveWaitsForRunningHandler(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	entered := make(chan struct{})
	unblock := make(chan struct{})
	var running, calls atomic.Int32
	remove := conn.Browser().OnEvent("Test.slow", func(cdp.Event) {
		running.Add(1)
		calls.Add(1)
		if calls.Load() == 1 {
			close(entered)
			<-unblock
		}
		running.Add(-1)
	})
	_ = fake.Emit("", "Test.slow", nil)
	<-entered
	removed := make(chan struct{})
	go func() { remove(); close(removed) }()
	select {
	case <-removed:
		t.Fatal("remove returned while the handler was running")
	case <-time.After(20 * time.Millisecond): // negative check: nothing to wait on
	}
	close(unblock)
	<-removed
	if running.Load() != 0 {
		t.Fatal("handler still running after remove returned")
	}
	_ = fake.Emit("", "Test.slow", nil)
	if err := conn.Browser().Call(testCtx(t), "Test.sync", nil, nil); err != nil {
		t.Fatal(err)
	}
	// One more dispatcher round trip: an event after the sync point.
	synced := make(chan struct{})
	conn.Browser().OnEvent("Test.sync2", func(cdp.Event) { close(synced) })
	_ = fake.Emit("", "Test.sync2", nil)
	<-synced
	if calls.Load() != 1 {
		t.Fatalf("handler called %d times, want 1", calls.Load())
	}
}

// A flood of critical events (never shed) that passes the hard cap fails the
// session loudly instead of growing without bound.
func TestCriticalFloodFailsSession(t *testing.T) {
	cdp.CheckNoLeaks(t)
	notes := newNoticeLog()
	conn, fake := cdptest.Start(t, cdp.Options{MailboxEvents: 10, OnNotice: notes.add})
	page := attach(t, conn, fake, "", "P", "page")
	block := make(chan struct{})
	entered := make(chan struct{})
	page.OnEvent("Test.block", func(cdp.Event) { close(entered); <-block })
	_ = fake.Emit("P", "Test.block", nil)
	<-entered // the dispatcher is stuck; events now pile up
	for range 30 {
		if err := fake.Emit("P", "Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-page.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session not failed after its queue passed the hard cap")
	}
	close(block)
	if !errors.Is(page.Err(), cdp.ErrEventOverflow) || !errors.Is(page.Err(), cdp.ErrSessionDetached) {
		t.Fatalf("page.Err() = %v", page.Err())
	}
	if n := notes.wait(t, cdp.NoticeOverflow, 1); n[len(n)-1].Data["fatal"] != true {
		t.Fatalf("overflow notices: %+v", n)
	}
	if err := conn.Browser().Call(testCtx(t), "Test.ping", nil, nil); err != nil {
		t.Fatalf("connection broken by one session's overflow: %v", err)
	}
}

// Debug domains are reachable only through EnableDebugDomains, and only in
// ModeOff. Debug mode never enables the Debugger domain, so a page's
// debugger statement cannot pause it: async stacks are set on top of
// Runtime alone, and undone on disable.
func TestEnableDebugDomains(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, rec, _ := policyConn(t, cdp.ModeStandard)
	page := attach(t, conn, fake, "", "P", "page")
	ctx := testCtx(t)
	err := page.EnableDebugDomains(ctx, 32)
	if !errors.Is(err, cdp.ErrPolicyDenied) || action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Fatalf("standard mode: %v", err)
	}
	if len(rec.Frames()) != 0 {
		t.Fatalf("frames written in standard mode: %+v", rec.Frames())
	}
	conn.Policy().SetMode(cdp.ModeOff)
	base := 0
	sent := func() []string {
		var out []string
		for _, f := range rec.Frames()[base:] {
			if f.SessionID != "P" {
				t.Errorf("frame on session %q: %+v", f.SessionID, f)
			}
			out = append(out, f.Method+" "+string(f.Params))
		}
		return out
	}
	want := func(step string, w ...string) {
		t.Helper()
		if got := sent(); !slices.Equal(got, w) {
			t.Fatalf("%s: frames\n got %q\nwant %q", step, got, w)
		}
	}

	if err := page.EnableDebugDomains(ctx, 32); err != nil {
		t.Fatal(err)
	}
	want("enable with async stacks",
		"Runtime.enable ",
		`Debugger.setAsyncCallStackDepth {"maxDepth":32}`)
	if err := page.DisableDebugDomains(ctx); err != nil {
		t.Fatal(err)
	}
	want("disable",
		"Runtime.enable ",
		`Debugger.setAsyncCallStackDepth {"maxDepth":32}`,
		`Debugger.setAsyncCallStackDepth {"maxDepth":0}`,
		"Runtime.disable ")

	base = len(rec.Frames())
	if err := page.EnableDebugDomains(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := page.DisableDebugDomains(ctx); err != nil {
		t.Fatal(err)
	}
	want("Runtime only", "Runtime.enable ", "Runtime.disable ")

	for _, f := range fake.Requests() {
		if f.Method == "Debugger.enable" || f.Method == "Debugger.setSkipAllPauses" {
			t.Fatalf("debug mode sent %s", f.Method)
		}
	}
	if conn.Audit().Count("Runtime.enable", cdp.VerdictWarned) != 2 {
		t.Fatalf("audit: %+v", conn.Audit().Counts())
	}
}

type failingWrite struct{ cdp.Transport }

func (failingWrite) WriteMessage([]byte) error { return errors.New("broken pipe") }

// A call whose write fails is in the audit log, marked WriteFailed.
func TestAuditMarksFailedWrite(t *testing.T) {
	cdp.CheckNoLeaks(t)
	fake := cdptest.New(cdptest.Options{})
	conn := cdp.NewConn(failingWrite{fake.Transport()}, cdp.Options{})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	err := conn.Browser().Call(context.Background(), "Page.enable", nil, nil)
	if !errors.Is(err, cdp.ErrDisconnected) {
		t.Fatalf("got %v", err)
	}
	e := conn.Audit().Entries()
	if len(e) != 1 || e[0].Method != "Page.enable" || !e[0].WriteFailed {
		t.Fatalf("audit entries: %+v", e)
	}
}
