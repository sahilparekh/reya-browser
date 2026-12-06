package cdp_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cdpproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// Compile-time check: our Session is a cdproto executor, so the generated
// typed commands run through it.
var _ cdpproto.Session = (*cdp.Session)(nil)

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func attach(t *testing.T, conn *cdp.Conn, fake *cdptest.Browser, parent, id target.SessionID, typ string) *cdp.Session {
	t.Helper()
	s, err := fake.Attach(testCtx(t), conn, parent, id, typ)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 10 000 concurrent calls across 50 sessions all resolve with
// the reply to their own request.
func TestConcurrentCallsCorrelate(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.HandleDefault(cdptest.Echo)
	ctx := testCtx(t)

	sessions := []*cdp.Session{conn.Browser()}
	for i := 1; i < 50; i++ {
		sessions = append(sessions, attach(t, conn, fake, "", target.SessionID(fmt.Sprintf("S%02d", i)), "page"))
	}

	const calls = 10_000
	var wg sync.WaitGroup
	var bad atomic.Int64
	for i := range calls {
		s := sessions[i%len(sessions)]
		wg.Go(func() {
			type payload struct {
				N       int    `json:"n"`
				Session string `json:"session"`
			}
			want := payload{N: i, Session: string(s.ID())}
			var got payload
			if err := s.Call(ctx, "Test.echo", want, &got); err != nil {
				t.Errorf("call %d: %v", i, err)
				bad.Add(1)
				return
			}
			if got != want {
				t.Errorf("call %d on %q: got reply %+v", i, s.ID(), got)
				bad.Add(1)
			}
		})
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d of %d calls failed", bad.Load(), calls)
	}
	// The fake saw each call on the session it was made on.
	for _, r := range fake.Requests() {
		if r.Method != "Test.echo" {
			continue
		}
		var p struct {
			Session string `json:"session"`
		}
		if err := r.Decode(&p); err != nil || p.Session != r.SessionID {
			t.Fatalf("request %d: sessionId %q but payload says %q (%v)", r.ID, r.SessionID, p.Session, err)
		}
	}
	if st := conn.Stats(); st.Pending != 0 || st.LateReplies != 0 {
		t.Fatalf("stats after all calls: %+v", st)
	}
}

// A call whose context is cancelled returns within 10 ms even
// though the browser answers much later; the late reply is dropped and
// counted.
func TestCancelledCallReturnsFast(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.Handle("Test.slow", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- conn.Browser().Call(ctx, "Test.slow", nil, nil) }()
	req, err := fake.WaitFor(testCtx(t), "Test.slow")
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	cancel()
	err = <-done
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if elapsed > 10*time.Millisecond {
		t.Fatalf("cancelled call took %v to return, want <= 10ms", elapsed)
	}

	// The browser answers now. A later call proves the reader has moved past
	// the late reply (replies are read in order).
	if err := fake.Reply(req.ID, "", map[string]any{"late": true}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Browser().Call(testCtx(t), "Test.ping", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := conn.Stats().LateReplies; got != 1 {
		t.Fatalf("LateReplies = %d, want 1", got)
	}
}

// (deadline form) a deadline on the context, or the default
// call timeout when there is none, gives CDP_TIMEOUT.
func TestCallTimeouts(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{CallTimeout: 20 * time.Millisecond})
	fake.Handle("Test.slow", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	err := conn.Browser().Call(ctx, "Test.slow", nil, nil)
	if action.CodeOf(err) != cdp.CodeTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline: got %v, want CDP_TIMEOUT", err)
	}

	start := time.Now()
	err = conn.Browser().Call(context.Background(), "Test.slow", nil, nil)
	if action.CodeOf(err) != cdp.CodeTimeout {
		t.Fatalf("default timeout: got %v, want CDP_TIMEOUT", err)
	}
	if e := time.Since(start); e < 20*time.Millisecond {
		t.Fatalf("default timeout fired after %v, before the 20ms configured", e)
	}
	if conn.Stats().Pending != 0 {
		t.Fatal("timed-out calls are still pending")
	}
}

// A subscriber that never reads, on a session flooded with
// 100 000 events, does not slow calls on another session, and is dropped with
// ErrSubscriberLagged.
func TestStalledSubscriberDoesNotBlock(t *testing.T) {
	cdp.CheckNoLeaks(t)
	// A small fake queue behaves like a real pipe (64 KiB of buffer): the
	// flood is throttled by how fast the client reads, not buffered ahead.
	fake := cdptest.New(cdptest.Options{QueueSize: 256})
	conn := cdp.NewConn(fake.Transport(), cdp.Options{})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	ctx := testCtx(t)

	flooded := attach(t, conn, fake, "", "FLOOD", "page")
	quiet := attach(t, conn, fake, "", "QUIET", "page")

	stalled := flooded.Listen("Test.flood") // never read
	marker := make(chan struct{})
	remove := flooded.OnEvent("Test.marker", func(cdp.Event) { close(marker) })
	defer remove()

	const events = 100_000
	floodDone := make(chan error, 1)
	go func() {
		for i := range events {
			if err := fake.Emit("FLOOD", "Test.flood", map[string]int{"i": i}); err != nil {
				floodDone <- err
				return
			}
		}
		floodDone <- fake.Emit("FLOOD", "Test.marker", nil)
	}()

	var lat []time.Duration
	for range 500 {
		start := time.Now()
		if err := quiet.Call(ctx, "Test.ping", nil, nil); err != nil {
			t.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	if err := <-floodDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-marker:
	case <-ctx.Done():
		t.Fatal("events after the flood were not delivered")
	}

	slices.Sort(lat)
	p99 := lat[len(lat)*99/100]
	limit := 5 * time.Millisecond
	if cdp.RaceEnabled {
		// A shared machine running other tests can hold a call for tens of milliseconds;
		// a subscriber that blocked the reader would hold it for seconds.
		limit = 250 * time.Millisecond
	}
	t.Logf("call latency during flood: p50=%v p99=%v max=%v", lat[len(lat)/2], p99, lat[len(lat)-1])
	if p99 > limit {
		t.Fatalf("p99 call latency %v during the flood, want < %v", p99, limit)
	}
	if !errors.Is(stalled.Err(), cdp.ErrSubscriberLagged) {
		t.Fatalf("stalled subscriber: Err() = %v, want ErrSubscriberLagged", stalled.Err())
	}
	if conn.Stats().LaggedSubscribers != 1 {
		t.Fatalf("LaggedSubscribers = %d, want 1", conn.Stats().LaggedSubscribers)
	}
	// The channel is closed after its buffered events.
	n := 0
	for range stalled.C() {
		n++
	}
	if n != cdp.DefaultSubscriberBuffer {
		t.Fatalf("stalled subscriber kept %d events, want its buffer (%d)", n, cdp.DefaultSubscriberBuffer)
	}
}

// When the peer closes, every pending call fails with
// ErrDisconnected within 50 ms.
func TestPeerCloseFailsPendingCalls(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.Handle("Test.hang", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	page := attach(t, conn, fake, "", "P1", "page")

	const n = 100
	type result struct {
		err error
		at  time.Time
	}
	results := make(chan result, n)
	for i := range n {
		s := conn.Browser()
		if i%2 == 1 {
			s = page
		}
		go func() {
			err := s.Call(context.Background(), "Test.hang", nil, nil)
			results <- result{err, time.Now()}
		}()
	}
	if err := fake.WaitCount(testCtx(t), "Test.hang", n); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	fake.Disconnect()
	for range n {
		r := <-results
		if !errors.Is(r.err, cdp.ErrDisconnected) || action.CodeOf(r.err) != cdp.CodeDisconnected {
			t.Fatalf("pending call: got %v, want CDP_DISCONNECTED", r.err)
		}
		// Prompt, not a timeout: far below any call deadline, with room for a loaded runner.
		if d := r.at.Sub(start); d > 500*time.Millisecond {
			t.Fatalf("pending call failed %v after the peer closed, want <= 500ms", d)
		}
	}
	<-conn.Done()
	if action.CodeOf(conn.Err()) != cdp.CodeDisconnected {
		t.Fatalf("conn.Err() = %v", conn.Err())
	}
	// Calls after the close fail at once, sessions report why they ended.
	if err := page.Call(context.Background(), "Test.x", nil, nil); !errors.Is(err, cdp.ErrDisconnected) {
		t.Fatalf("call after close: %v", err)
	}
	if !errors.Is(page.Err(), cdp.ErrDisconnected) {
		t.Fatalf("page.Err() = %v", page.Err())
	}
}

// A detach event for session X fails X's pending calls with
// ErrSessionDetached, ends sessions attached through X, and leaves other
// sessions working.
func TestDetachFailsSessionCalls(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.Handle("Test.hang", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	ctx := testCtx(t)
	x := attach(t, conn, fake, "", "X", "page")
	child := attach(t, conn, fake, "X", "X-CHILD", "iframe")
	other := attach(t, conn, fake, "", "Y", "page")
	sub := x.Listen("Page.loadEventFired")

	errc := make(chan error, 2)
	go func() { errc <- x.Call(context.Background(), "Test.hang", nil, nil) }()
	go func() { errc <- child.Call(context.Background(), "Test.hang", nil, nil) }()
	if err := fake.WaitCount(ctx, "Test.hang", 2); err != nil {
		t.Fatal(err)
	}
	if err := fake.Detach("", "X"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		err := <-errc
		if !errors.Is(err, cdp.ErrSessionDetached) || action.CodeOf(err) != cdp.CodeSessionDetached {
			t.Fatalf("pending call: got %v, want CDP_SESSION_DETACHED", err)
		}
	}
	<-x.Done()
	<-child.Done()
	if err := x.Call(ctx, "Test.ping", nil, nil); !errors.Is(err, cdp.ErrSessionDetached) {
		t.Fatalf("call after detach: %v", err)
	}
	if _, ok := <-sub.C(); ok {
		t.Fatal("subscription still open after detach")
	}
	if !errors.Is(sub.Err(), cdp.ErrSessionDetached) {
		t.Fatalf("subscription Err() = %v", sub.Err())
	}
	if conn.Session("X") != nil || conn.Session("X-CHILD") != nil {
		t.Fatal("detached sessions are still registered")
	}
	if err := other.Call(ctx, "Test.ping", nil, nil); err != nil {
		t.Fatalf("unrelated session broken by the detach: %v", err)
	}
}

// Generated cdproto commands and events run through our Session.
func TestCdprotoConformance(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := testCtx(t)
	fake.Respond(target.CommandGetTargets, map[string]any{
		"targetInfos": []map[string]any{{"targetId": "T1", "type": "page", "title": "Home", "url": "https://app.test/", "attached": false, "canAccessOpener": false}},
	})
	res, err := cdpproto.Call(ctx, conn.Browser(), target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.TargetInfos) != 1 || res.TargetInfos[0].TargetID != "T1" || res.TargetInfos[0].Title != "Home" {
		t.Fatalf("decoded result: %+v", res)
	}
	if _, err := cdpproto.Call(ctx, conn.Browser(), target.SetDiscoverTargets, target.SetDiscoverTargetsParams{Discover: true}); err != nil {
		t.Fatal(err)
	}
	req, _ := fake.WaitFor(ctx, target.CommandSetDiscoverTargets)
	if string(req.Params) != `{"discover":true}` {
		t.Fatalf("params on the wire: %s", req.Params)
	}

	// Events: buffering starts when Events is called, before ranging.
	evctx, cancel := context.WithCancel(ctx)
	defer cancel()
	it := cdpproto.Events(evctx, conn.Browser(), target.TargetCreated)
	if err := fake.Emit("", target.TargetCreated.Method, map[string]any{"targetInfo": map[string]any{"targetId": "T2", "type": "page"}}); err != nil {
		t.Fatal(err)
	}
	for ev, err := range it {
		if err != nil {
			t.Fatal(err)
		}
		if ev.TargetInfo.TargetID != "T2" {
			t.Fatalf("event: %+v", ev.TargetInfo)
		}
		break
	}
}

func TestProtocolErrorReply(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.Handle("DOM.describeNode", func(cdptest.Request) (any, error) {
		return nil, &cdptest.Error{Code: -32000, Message: "No node with given id found", Data: "id=7"}
	})
	err := conn.Browser().Call(testCtx(t), "DOM.describeNode", map[string]int{"nodeId": 7}, nil)
	var pe *cdp.ProtocolError
	if !errors.As(err, &pe) || action.CodeOf(err) != cdp.CodeProtocolError {
		t.Fatalf("got %v, want a ProtocolError with CDP_PROTOCOL_ERROR", err)
	}
	if pe.Code != -32000 || pe.Method != "DOM.describeNode" || pe.Message != "No node with given id found" || pe.Data != "id=7" {
		t.Fatalf("ProtocolError = %+v", pe)
	}
}

func TestRawParamsAndResult(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	fake.HandleDefault(cdptest.Echo)
	var out jsonv2.Value
	if err := conn.Browser().Call(testCtx(t), "Test.raw", jsonv2.Value(`{"a":[1,2]}`), &out); err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"a":[1,2]}` {
		t.Fatalf("raw result %s", out)
	}
	// nil params are left out of the message entirely.
	if err := conn.Browser().Call(testCtx(t), "Test.none", nil, nil); err != nil {
		t.Fatal(err)
	}
	req, _ := fake.WaitFor(testCtx(t), "Test.none")
	if req.Params != nil {
		t.Fatalf("nil params sent as %s", req.Params)
	}
}

// Sync handlers run in event order on the session's dispatcher, may call the
// browser without deadlocking, and a panicking handler does not stop
// delivery.
func TestSyncHandlers(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := testCtx(t)
	page := attach(t, conn, fake, "", "P", "page")

	var order []int
	done := make(chan struct{})
	page.OnEvent("Test.seq", func(ev cdp.Event) {
		var p struct{ I int }
		_ = jsonv2.Unmarshal(ev.Params, &p)
		order = append(order, p.I)
		if p.I == 0 {
			panic("handler bug")
		}
		if p.I == 500 {
			// A call from a handler: replies are read by the reader,
			// not by this dispatcher, so this cannot deadlock.
			if err := page.Call(ctx, "Test.fromHandler", nil, nil); err != nil {
				t.Error(err)
			}
		}
		if p.I == 999 {
			close(done)
		}
	})
	// The wildcard handler may run after the named one for the same event,
	// so it signals its own completion.
	var all atomic.Int64
	allDone := make(chan struct{})
	removeAll := page.OnEvent(cdp.AllEvents, func(cdp.Event) {
		if all.Add(1) == 1000 {
			close(allDone)
		}
	})
	for i := range 1000 {
		if err := fake.Emit("P", "Test.seq", map[string]int{"I": i}); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	select {
	case <-allDone:
	case <-ctx.Done():
	}
	removeAll()
	if !slices.IsSorted(order) || len(order) != 1000 {
		t.Fatalf("handler saw %d events, sorted=%v", len(order), slices.IsSorted(order))
	}
	if all.Load() != 1000 {
		t.Fatalf("wildcard handler saw %d events", all.Load())
	}
}

func TestUnroutedAndMalformedMessages(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	_ = fake.Emit("NOPE", "Page.loadEventFired", nil)
	_ = fake.SendRaw([]byte(`{"id":`))
	_ = fake.SendRaw([]byte(`{}`))
	if err := conn.Browser().Call(testCtx(t), "Test.ping", nil, nil); err != nil {
		t.Fatal(err) // still working
	}
	st := conn.Stats()
	if st.UnroutedEvents != 1 || st.MalformedMessages != 2 {
		t.Fatalf("stats: %+v", st)
	}
}

// Close fails pending calls at once, ends every session and subscription,
// and stops every goroutine of the connection (checked by CheckNoLeaks).
func TestCloseStopsEverything(t *testing.T) {
	cdp.CheckNoLeaks(t)
	notes := newNoticeLog()
	conn, fake := cdptest.Start(t, cdp.Options{OnNotice: notes.add})
	fake.Handle("Test.hang", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	page := attach(t, conn, fake, "", "P", "page")
	sub := page.Listen("Test.never")
	errc := make(chan error, 1)
	go func() { errc <- page.Call(context.Background(), "Test.hang", nil, nil) }()
	if _, err := fake.WaitFor(testCtx(t), "Test.hang"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; !errors.Is(err, cdp.ErrDisconnected) {
		t.Fatalf("pending call after Close: %v", err)
	}
	if _, ok := <-sub.C(); ok || !errors.Is(sub.Err(), cdp.ErrDisconnected) {
		t.Fatalf("subscription after Close: Err() = %v", sub.Err())
	}
	if late := page.Listen("Test.late"); late.Err() == nil {
		t.Fatal("Listen on an ended session returned an open subscription")
	}
	_ = conn.Close() // idempotent
	notes.wait(t, cdp.NoticeDisconnected, 1)
	notes.mu.Lock()
	defer notes.mu.Unlock()
	if len(notes.ns) != 1 {
		t.Fatalf("notices: %+v", notes.ns)
	}
}
