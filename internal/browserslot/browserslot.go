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

// Acquire waits for a free slot and holds it until the test (and its cleanups registered
// earlier) ends. Call it before starting the browser, so the browser closes before the slot is
// given back.
func Acquire(t testing.TB) {
	t.Helper()
	release, err := acquire(Dir(), Slots(), 20*time.Minute)
	if err != nil {
		t.Fatalf("browser slot: %v", err)
	}
	t.Cleanup(release)
}
