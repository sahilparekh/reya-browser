package hitltest

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/launcher"
)

// logCloseFailures reports every browser close the service's log says could not be confirmed
// (BROWSER_CLOSE_INCOMPLETE), with the whole error and the close's timeline, so that what fails
// after it (a temporary directory that cannot be removed while a process holds it) says why. A
// close like that is not a failure of the test by itself.
func logCloseFailures(t testing.TB, logs *syncLog) {
	t.Helper()
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "could not be confirmed gone") || strings.Contains(l, string(launcher.CodeCloseIncomplete)) {
			t.Logf("browser close: %s", l)
		}
	}
}
