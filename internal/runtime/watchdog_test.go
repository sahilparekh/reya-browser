package runtime

import (
	"fmt"
	"os"
	goruntime "runtime"
	"testing"
	"time"
)

// watchdog ends the test binary with every goroutine's stack when the test (its cleanups
// included) has not finished d after this call. A deadlock then fails within d, with the cycle
// in the output, instead of at the package timeout while the test holds its browser slots.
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
			buf = buf[:goruntime.Stack(buf, true)]
			fmt.Fprintf(os.Stderr, "\n%s: still running after %s, likely a deadlock; every goroutine:\n\n%s\n", name, d, buf)
			os.Exit(2)
		}
	}()
}
