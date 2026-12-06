package browserslot

import (
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlotsAreExclusive(t *testing.T) {
	dir := t.TempDir()
	var held, most atomic.Int32
	done := make(chan struct{})
	for range 6 {
		go func() {
			defer func() { done <- struct{}{} }()
			release, err := acquire(dir, 2, 10*time.Second, gateWait)
			if err != nil {
				t.Error(err)
				return
			}
			n := held.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			held.Add(-1)
			release()
		}()
	}
	for range 6 {
		<-done
	}
	if m := most.Load(); m < 1 || m > 2 {
		t.Errorf("%d held at once", m)
	}
	if _, err := acquire(dir, 0, 0, 0); err == nil {
		t.Error("zero slots acquired")
	}
	t.Setenv("REYA_BROWSER_TEST_BROWSERS", "3")
	if Slots() != 3 {
		t.Error("override ignored")
	}
}

// A test waiting for every slot gets them as soon as the running tests end, before tests that
// start meanwhile, and holds them all until it releases them.
func TestAcquireAllWaitsForRunningAndGoesFirst(t *testing.T) {
	dir := t.TempDir()
	running, err := acquire(dir, 2, time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		release func()
		err     error
	}
	allDone := make(chan result, 1)
	go func() {
		r, err := acquireAll(dir, 2, 10*time.Second)
		allDone <- result{r, err}
	}()
	// Wait until it holds the gate: a first slot is then refused while the gate holds.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if r, ok, err := tryLock(gatePath(dir), false); err != nil {
			t.Fatal(err)
		} else if !ok {
			break
		} else {
			r()
		}
		if time.Now().After(deadline) {
			t.Fatal("acquireAll never took the gate")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := acquire(dir, 2, 300*time.Millisecond, time.Minute); err == nil {
		t.Fatal("a first slot was taken while a test waited for every slot")
	}
	select {
	case r := <-allDone:
		t.Fatalf("acquireAll returned while a slot was held: %v", r.err)
	default:
	}
	newcomer := make(chan result, 1)
	go func() {
		r, err := acquire(dir, 2, 10*time.Second, time.Minute)
		newcomer <- result{r, err}
	}()
	time.Sleep(100 * time.Millisecond)
	running()
	all := <-allDone
	if all.err != nil {
		t.Fatal(all.err)
	}
	select {
	case r := <-newcomer:
		t.Fatalf("a newcomer got a slot while every slot was held: %v", r.err)
	case <-time.After(300 * time.Millisecond):
	}
	all.release()
	if r := <-newcomer; r.err != nil {
		t.Fatal(r.err)
	} else {
		r.release()
	}
}

// A test that holds one slot and takes a second (no gate) is not held up by a test waiting for
// every slot, which never holds some while it waits for the rest.
func TestAcquireAllDoesNotDeadlockWithTwoSlotTest(t *testing.T) {
	dir := t.TempDir()
	first, err := acquire(dir, 2, time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	allDone := make(chan error, 1)
	var releaseAll func()
	go func() {
		var err error
		releaseAll, err = acquireAll(dir, 2, 10*time.Second)
		allDone <- err
	}()
	time.Sleep(100 * time.Millisecond)
	second, err := acquire(dir, 2, 2*time.Second, 0)
	if err != nil {
		t.Fatalf("second slot of a running test: %v", err)
	}
	second()
	first()
	if err := <-allDone; err != nil {
		t.Fatal(err)
	}
	releaseAll()
}

// In a test that holds every slot, Acquire does nothing.
func TestAcquireInsideAcquireAll(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	t.Run("inner", func(t *testing.T) {
		AcquireAll(t)
		Acquire(t) // would wait for a slot this test holds
		Acquire(t)
	})
}
