package session

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
)

// watchdog ends the test binary with every goroutine's stack when the test (its cleanups
// included) has not finished d after this call. A deadlock then fails in seconds with the
// cycle in the output, instead of waiting for the package timeout while it holds browsers.
// Call it before anything whose cleanup could hang, so that its own cleanup runs last.
func watchdog(t testing.TB, d time.Duration) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	name := t.Name()
	go func() {
		select {
		case <-done:
		case <-time.After(d):
			buf := make([]byte, 8<<20)
			buf = buf[:runtime.Stack(buf, true)]
			fmt.Fprintf(os.Stderr, "\n%s: still running after %s, likely a deadlock; every goroutine:\n\n%s\n", name, d, buf)
			os.Exit(2)
		}
	}()
}

// A call by the lease owner renews the lease and publishes lease.renewed while it holds the
// session's lock; the publish runs the bus's transformers in place, and the service's asks
// the manager whether the session is privately paused. Meanwhile the warm pool's size check
// (like the reaper, eviction and the limit checks) holds the manager's lock and waits for that
// session's lock. Answering must not take the manager's lock, or neither goroutine moves.
func TestPublishUnderSessionLockTakesNoManagerLock(t *testing.T) {
	watchdog(t, 20*time.Second)
	var (
		mp        atomic.Pointer[Manager]
		armed     atomic.Bool
		inPublish = make(chan struct{})
		proceed   = make(chan struct{})
	)
	h := newHarness(t, func(o *Options) {
		o.Bus.AddTransformer(func(e events.Event) (events.Event, bool) {
			if e.Type == EventLeaseRenew && armed.CompareAndSwap(true, false) {
				close(inPublish) // the renewing call holds the session's lock here
				<-proceed
			}
			// What the service's transformer asks.
			if m := mp.Load(); m != nil && e.Session != "" && m.PrivatelyPaused(e.Session) {
				e.Private = true
			}
			return e, true
		})
	})
	mp.Store(h.m)
	c, _ := caller("a")
	h.create(t, c, Config{Name: "x"})

	armed.Store(true)
	used := make(chan error, 1)
	go func() {
		_, err := h.m.Use(context.Background(), c, "x", Read, nil)
		used <- err
	}()
	<-inPublish
	counted := make(chan int, 1)
	go func() { counted <- h.m.liveSessions() }()
	// Go on once the size check holds the manager's lock (it then waits for the session's).
	for h.m.mu.TryLock() {
		h.m.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	close(proceed)
	if err := <-used; err != nil {
		t.Fatal(err)
	}
	if n := <-counted; n != 1 {
		t.Fatalf("live sessions: %d, want 1", n)
	}
}

// Everything that walks the sessions under the manager's lock (the pool, the reaper and the
// pause expiry, creates with their limit checks and eviction, List, StopIfIdle) runs against
// calls that renew leases and publish under a session's lock, with a transformer that reads
// the sessions as the service's does. Nothing may wait on another for good.
func TestSessionLocksDoNotDeadlockUnderLoad(t *testing.T) {
	watchdog(t, 60*time.Second)
	var mp atomic.Pointer[Manager]
	h := newPoolHarness(t, 1, func(o *Options) {
		o.Max = 3
		o.MaxPause = time.Nanosecond
		o.Bus.AddTransformer(func(e events.Event) (events.Event, bool) {
			if m := mp.Load(); m != nil && e.Session != "" && m.PrivatelyPaused(e.Session) {
				e.Private = true
			}
			return e, true
		})
	})
	mp.Store(h.m)
	a, _ := caller("a")
	h.create(t, a, Config{Name: "x"})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	loop := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		}()
	}
	ctx := context.Background()
	loop(func() { _, _ = h.m.Use(ctx, a, "x", Read, nil) })
	loop(func() { _, _ = h.m.Use(ctx, a, "x", Drive, nil) })
	loop(func() { h.m.Reap(ctx) })
	loop(func() { h.m.expirePauses() })
	loop(func() { h.m.List(a) })
	loop(func() { h.m.liveSessions(); h.m.poolMakeRoom() })
	loop(func() { h.m.StopIfIdle() }) // a session exists throughout: it never stops the manager
	loop(func() {
		b, _ := caller("b")
		if s, _, err := h.m.Create(ctx, b, Config{}); err == nil {
			if _, _, err := h.m.Close(ctx, b, s.id, false); err != nil {
				// Tolerated in this stress loop (it checks the lock order), but said.
				t.Logf("closing %s: %v", s.id, err)
			}
		}
	})
	time.Sleep(time.Second)
	close(stop)
	wg.Wait()
}
