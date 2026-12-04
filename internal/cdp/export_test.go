package cdp

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// RaceEnabled reports whether the test binary was built with -race. Timing
// thresholds are relaxed under the race detector, which slows code ~10x.
const RaceEnabled = raceEnabled

// CheckNoLeaks registers a cleanup that fails the test if any goroutine of
// this package or of cdptest is still running once the test's other cleanups
// (which close connections and fakes) have run. Call it first in a test, so
// its cleanup runs last.
func CheckNoLeaks(t testing.TB) {
	t.Helper()
	t.Cleanup(func() {
		// Goroutines finish asynchronously after signalling a WaitGroup,
		// so allow a short grace period; there is no channel to wait on
		// for "a goroutine has fully exited".
		deadline := time.Now().Add(2 * time.Second)
		for {
			leaked := leakedGoroutines()
			if len(leaked) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%d goroutine(s) still running after Close:\n\n%s", len(leaked), strings.Join(leaked, "\n\n"))
				return
			}
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
	})
}

func leakedGoroutines() []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []string
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(g, "testing.tRunner") || strings.Contains(g, "testing.(*T).Run") {
			continue // a test body, not ours
		}
		if strings.Contains(g, "reya-browser/internal/cdp.") || strings.Contains(g, "reya-browser/internal/cdp/cdptest.") {
			out = append(out, g)
		}
	}
	return out
}
