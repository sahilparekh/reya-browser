// Package browserslot caps how many real browsers tests run at once across test binaries:
// `go test ./...` runs packages in parallel, and each package's own limit does not see the
// others. A slot is an exclusive lock on one of a few files in the temporary directory, so it
// is released when the test ends or its process dies.
package browserslot

import (
	"os"
	"path/filepath"
	"strconv"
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

// Acquire waits for a free slot and holds it until the test (and its cleanups registered
// earlier) ends. Call it before starting the browser, so the browser closes before the slot is
// given back. The wait ends before the test binary's deadline (go test -timeout), so that a
// slot held by a hung test elsewhere fails this test with a message rather than a timeout.
func Acquire(t testing.TB) {
	t.Helper()
	wait := maxWait
	if dt, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if d, ok := dt.Deadline(); ok {
			wait = min(wait, max(time.Until(d)-slotMargin, time.Second))
		}
	}
	release, err := acquire(Dir(), Slots(), wait)
	if err != nil {
		t.Fatalf("browser slot: %v: other test processes held all %d slots that long (a hung test keeps its slot until it ends; look for its goroutine dump; REYA_BROWSER_TEST_BROWSERS sets the number)", err, Slots())
	}
	t.Cleanup(release)
}
