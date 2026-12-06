package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// A request whose session has moved to another page since it was made says so, with where the
// page is now; the sites are shown as the service keeps them (hosts in ASCII form).
func TestPrintRequestShowsMovedPage(t *testing.T) {
	q := runtime.SecretRequest{ID: "sr_1", Name: "ACME_PASS", Session: "work", Agent: "agent",
		Sites: []string{"app.test", "xn--pple-43d.com"}, PageOrigin: "https://app.test", OwnSites: []string{"app.test"},
		PageMoved: true, CurrentOrigin: "https://xn--pple-43d.com"}
	var b bytes.Buffer
	printRequest(&b, q, q.OwnSites)
	out := b.String()
	for _, want := range []string{"was on: https://app.test (when the request was made)", "moved since, to https://xn--pple-43d.com", "xn--pple-43d.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}
