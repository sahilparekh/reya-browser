// Package browserslot caps how many real browsers tests run at once across test binaries:
// `go test ./...` runs packages in parallel, and each package's own limit does not see the
// others. A slot is an exclusive lock on one of a few files in the temporary directory, so it
// is released when the test ends or its process dies.
//
// A test that loads the whole machine on purpose (to starve a browser of CPU) takes every slot
// with AcquireAll, so that no other test process runs a browser beside it: a browser that only
// happens to run at the same time would be starved too, and fail for no fault of its own.
package browserslot

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// DefaultSlots is how many browsers tests run at once on this machine, across packages.
// REYA_BROWSER_TEST_BROWSERS overrides it.
const DefaultSlots = 2

// Slots returns the configured number of slots.
func Slots() int {
	if n, err := strconv.Atoi(os.Getenv("REYA_BROWSER_TEST_BROWSERS")); err == nil && n > 0 {
		return n
	}
	return DefaultSlots
}

// Dir is where the slot files live.
func Dir() string { return filepath.Join(os.TempDir(), "reya-browser-test-browsers") }

// maxWait bounds the wait for a slot; slotMargin is the time left to the test binary's own
// deadline when the wait gives up, for the test to fail and clean up instead of timing out.
const (
	maxWait    = 20 * time.Minute
	slotMargin = time.Minute
)

// Polling intervals: a test waiting for every slot looks more often than one waiting for any,
// and nobody else takes a slot while it waits (see gateWait), so it gets them as they free up.
const (
	pollAny = 100 * time.Millisecond
	pollAll = 20 * time.Millisecond
)

// gateWait bounds how long a test that holds no slot yet waits while another test is waiting for
// every slot. After it, the test takes a free slot anyway: a test that waits for a second slot
// of its own from a subtest (which holds none itself) cannot keep the other waiting forever.
const gateWait = 3 * time.Minute

// held counts, per test, the slots it holds in this process; whole marks the tests that hold
// every slot. A test that holds a slot takes its next one without waiting at the gate, so a test
// that starts two browsers never waits for a test that waits for its first one.
var (
	mu    sync.Mutex
	held  = map[testing.TB]int{}
	whole = map[testing.TB]bool{}
)

// Acquire waits for a free slot and holds it until the test (and its cleanups registered
// earlier) ends. Call it before starting the browser, so the browser closes before the slot is
// given back. The wait ends before the test binary's deadline (go test -timeout), so that a
// slot held by a hung test elsewhere fails this test with a message rather than a timeout. In a
// test that holds every slot (AcquireAll) it does nothing.
func Acquire(t testing.TB) {
	t.Helper()
	mu.Lock()
	all, mine := whole[t], held[t]
	mu.Unlock()
	if all {
		return
	}
	gate := gateWait
	if mine > 0 {
		gate = 0
	}
	release, err := acquire(Dir(), Slots(), waitFor(t), gate)
	if err != nil {
		t.Fatalf("browser slot: %v: other test processes held all %d slots that long (a hung test keeps its slot until it ends; look for its goroutine dump; REYA_BROWSER_TEST_BROWSERS sets the number)", err, Slots())
	}
	mu.Lock()
	held[t]++
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		if held[t]--; held[t] <= 0 {
			delete(held, t)
		}
		mu.Unlock()
		release()
	})
}

// AcquireAll waits until it holds every slot, so that no other browser test runs on the machine,
// and holds them until the test ends. It is for a test that loads the machine on purpose. Call
// it at the start of the test, before anything that calls Acquire: Acquire then does nothing in
// this test (but not in its subtests).
func AcquireAll(t testing.TB) {
	t.Helper()
	release, err := acquireAll(Dir(), Slots(), waitFor(t))
	if err != nil {
		t.Fatalf("browser slots: %v: other tests kept running browsers that long (a hung test keeps its slot until it ends; look for its goroutine dump)", err)
	}
	mu.Lock()
	whole[t] = true
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(whole, t)
		mu.Unlock()
		release()
	})
}

// waitFor is how long t may wait for slots: maxWait, but ending slotMargin before its deadline.
func waitFor(t testing.TB) time.Duration {
	wait := maxWait
	if dt, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if d, ok := dt.Deadline(); ok {
			wait = min(wait, max(time.Until(d)-slotMargin, time.Second))
		}
	}
	return wait
}

func slotPath(dir string, i int) string { return filepath.Join(dir, fmt.Sprintf("slot-%d.lock", i)) }

// gatePath is the lock a test waiting for every slot holds exclusively; others check it with a
// shared lock before they take a first slot.
func gatePath(dir string) string { return filepath.Join(dir, "all.lock") }

// acquire takes the first free slot lock in dir, polling until one frees up or wait passes.
// For up to gate it first waits while a test waits for (or holds) every slot.
func acquire(dir string, slots int, wait, gate time.Duration) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	start := time.Now()
	deadline := start.Add(wait)
	for {
		open := true
		if time.Since(start) < gate {
			release, ok, err := tryLock(gatePath(dir), false)
			if err != nil {
				return nil, err
			}
			if open = ok; ok {
				release()
			}
		}
		if open {
			for i := range slots {
				release, ok, err := tryLock(slotPath(dir, i), true)
				if err != nil {
					return nil, err
				}
				if ok {
					return release, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no free slot in %s after %s", dir, wait)
		}
		time.Sleep(pollAny)
	}
}

// acquireAll takes the gate, which keeps tests that hold no slot from taking one, then waits
// until every slot is free and takes them all at once. It never holds some slots while waiting
// for others, so a test that holds one slot and waits for a second cannot deadlock with it.
func acquireAll(dir string, slots int, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	var openGate func()
	for {
		release, ok, err := tryLock(gatePath(dir), true)
		if err != nil {
			return nil, err
		}
		if ok {
			openGate = release
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("another test waited for every slot in %s for %s", dir, wait)
		}
		time.Sleep(pollAll)
	}
	for {
		var got []func()
		all := true
		for i := range slots {
			release, ok, err := tryLock(slotPath(dir, i), true)
			if err != nil {
				for _, r := range got {
					r()
				}
				openGate()
				return nil, err
			}
			if !ok {
				all = false
				break
			}
			got = append(got, release)
		}
		if all {
			return func() {
				for _, r := range got {
					r()
				}
				openGate()
			}, nil
		}
		for _, r := range got {
			r()
		}
		if time.Now().After(deadline) {
			openGate()
			return nil, fmt.Errorf("the %d slots in %s were never all free at once in %s", slots, dir, wait)
		}
		time.Sleep(pollAll)
	}
}
