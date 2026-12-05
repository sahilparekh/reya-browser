package cdp_test

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// stallPage attaches session P on a connection with a 10-event mailbox and
// blocks P's dispatcher until the returned func is called.
func stallPage(t *testing.T, opts cdp.Options) (*cdp.Conn, *cdptest.Browser, *cdp.Session, func()) {
	t.Helper()
	opts.MailboxEvents = 10
	conn, fake := cdptest.Start(t, opts)
	page := attach(t, conn, fake, "", "P", "page")
	block := make(chan struct{})
	entered := make(chan struct{})
	page.OnEvent("Test.block", func(cdp.Event) { close(entered); <-block })
	if err := fake.Emit("P", "Test.block", nil); err != nil {
		t.Fatal(err)
	}
	<-entered
	var once atomic.Bool
	unblock := func() {
		if once.CompareAndSwap(false, true) {
			close(block)
		}
	}
	t.Cleanup(unblock)
	return conn, fake, page, unblock
}

// flood emits n non-critical events on P, then waits until the reader has
// queued them all (a browser-session event behind them has been delivered).
func flood(t *testing.T, conn *cdp.Conn, fake *cdptest.Browser, n int) {
	t.Helper()
	for range n {
		if err := fake.Emit("P", "Test.noise", nil); err != nil {
			t.Fatal(err)
		}
	}
	synced := make(chan struct{})
	remove := conn.Browser().OnEvent("Test.sync", func(cdp.Event) { close(synced) })
	defer remove()
	if err := fake.Emit("", "Test.sync", nil); err != nil {
		t.Fatal(err)
	}
	<-synced
}

// A session's holder learns that its events were shed, with the count, while
// the session's dispatcher is still stuck: the report does not wait for it.
// The counts reported add up to DroppedEvents and to the connection's notices.
func TestOnOverflowReportsShedEvents(t *testing.T) {
	cdp.CheckNoLeaks(t)
	notes := newNoticeLog()
	conn, fake, page, unblock := stallPage(t, cdp.Options{OnNotice: notes.add})
	reports := make(chan int, 100)
	page.OnOverflow(func(n int) { reports <- n })
	other := attach(t, conn, fake, "", "Q", "page")
	other.OnOverflow(func(n int) { t.Errorf("session Q told of %d drops it did not have", n) })

	flood(t, conn, fake, 50)
	total := page.DroppedEvents()
	if total == 0 {
		t.Fatal("no events dropped; the test did not overflow the mailbox")
	}
	var got uint64
	for got < total {
		select {
		case n := <-reports:
			if n <= 0 {
				t.Fatalf("reported %d", n)
			}
			got += uint64(n)
		case <-time.After(5 * time.Second):
			t.Fatalf("reported %d of %d dropped events", got, total)
		}
	}
	if got != total {
		t.Fatalf("reported %d, DroppedEvents %d", got, total)
	}
	if other.DroppedEvents() != 0 {
		t.Fatalf("session Q dropped %d", other.DroppedEvents())
	}
	// Notices are asynchronous too; wait until they account for every drop.
	var noticed uint64
	for want := 1; noticed < total; want++ {
		noticed = 0
		for _, n := range notes.wait(t, cdp.NoticeOverflow, want) {
			if n.SessionID == "P" {
				noticed += uint64(n.Data["dropped"].(int))
			}
		}
	}
	if noticed != total {
		t.Fatalf("notices say %d dropped, DroppedEvents %d", noticed, total)
	}
	unblock()
	if page.Err() != nil {
		t.Fatalf("soft overflow failed the session: %v", page.Err())
	}
}

// The overflow callback may call back into the session (a call, a new
// handler, its own remove func) while the dispatcher is stuck, and the
// removal takes effect: no later report reaches it.
func TestOnOverflowCallbackReentersSession(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, page, unblock := stallPage(t, cdp.Options{})
	ctx := testCtx(t)
	done := make(chan error, 1)
	var calls atomic.Int32
	var remove func()
	registered := make(chan struct{})
	remove = page.OnOverflow(func(int) {
		<-registered
		if calls.Add(1) > 1 {
			t.Error("called again after removing itself")
			return
		}
		err := page.Call(ctx, "Test.ping", nil, nil)
		page.OnEvent("Test.other", func(cdp.Event) {})()
		inner := page.OnOverflow(func(int) {})
		inner()
		remove()
		done <- err
	})
	close(registered)
	// A second registration that sees every report, to know when the first
	// would have been called again.
	later := make(chan int, 100)
	page.OnOverflow(func(n int) { later <- n })

	flood(t, conn, fake, 30)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("call from the overflow callback: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("overflow callback did not complete while the dispatcher was stuck")
	}
	<-later
	before := page.DroppedEvents()
	flood(t, conn, fake, 30)
	if page.DroppedEvents() == before {
		t.Fatal("second flood dropped nothing")
	}
	var seen uint64
	for seen < page.DroppedEvents()-before {
		select {
		case n := <-later:
			seen += uint64(n)
		case <-time.After(5 * time.Second):
			t.Fatal("second overflow not reported")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("removed callback ran %d times", calls.Load())
	}
	unblock()
}

// remove waits for a report in progress, and after it returns the callback is
// never called again. A panicking callback does not break later reports.
func TestOnOverflowRemoveWaits(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, page, unblock := stallPage(t, cdp.Options{})
	inside := make(chan struct{})
	release := make(chan struct{})
	var after atomic.Bool
	var removed atomic.Bool
	var first atomic.Bool
	remove := page.OnOverflow(func(int) {
		if removed.Load() {
			after.Store(true)
		}
		if first.CompareAndSwap(false, true) {
			close(inside)
			<-release
		}
	})
	page.OnOverflow(func(int) { panic("boom") })
	flood(t, conn, fake, 30)
	<-inside
	returned := make(chan struct{})
	go func() {
		remove()
		removed.Store(true)
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("remove returned while the callback was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-returned
	probe := make(chan struct{}, 100)
	page.OnOverflow(func(int) { probe <- struct{}{} })
	flood(t, conn, fake, 30)
	select {
	case <-probe:
	case <-time.After(5 * time.Second):
		t.Fatal("reports stopped after a callback panicked")
	}
	if after.Load() {
		t.Fatal("callback ran after remove returned")
	}
	unblock()
}
