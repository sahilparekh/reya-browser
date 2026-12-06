package runtime

import (
	"strings"
	"testing"
	"time"
)

// A secret is typed over plain http only when its site pattern opts in with "http://". An agent
// can ask for exactly that; the request must not count as naming "the page's own site" (no
// warning), and an answer that names no sites (the operator route, the dashboard's default)
// must not store the plain-http pattern. The person confirmed a sign-in on the https page they
// saw; the secret must not become typeable on http://, where anyone on the network path reads it.
func TestReviewSecretRequestOptsIntoPlainHTTPUnwarned(t *testing.T) {
	if matchesPage([]string{"http://app.test"}, "https://app.test") {
		t.Error(`a requested site "http://app.test" counts as the page's own site: the request shows no warning`)
	}
	svc, v, _, _ := review10Service(t)
	openTestRequest(svc, "sr_http", "HTTP_PASS", []string{"http://app.test"}, time.Now().Add(time.Hour))
	_, _, err := svc.ProvideSecret("sr_http", []byte("Typed-By-Person-7741"), nil)
	if err != nil {
		return // refused: nothing was stored
	}
	m, derr := v.Describe("HTTP_PASS")
	if derr != nil {
		t.Fatal(derr)
	}
	for _, d := range m.Domains {
		if strings.HasPrefix(d, "http://") {
			t.Errorf("an answer that named no sites stored the agent's plain-http pattern: %v", m.Domains)
		}
	}
}

// Only the page's exact origin over https counts as the page's own site: the same host, no
// wildcard or leading dot, no plain http, and the page's port (a pattern without a port allows
// every port, so it counts only for a page on the default one). Anything broader is warned about
// and never taken by default.
func TestReviewSecretRequestOwnSiteIsTheExactOrigin(t *testing.T) {
	for _, c := range []struct {
		site, origin string
		own          bool
	}{
		{"app.test", "https://app.test", true},
		{"APP.test", "https://app.test", true},
		{"https://app.test", "https://app.test", true},
		{"app.test:443", "https://app.test", true},
		{"app.test:8443", "https://app.test:8443", true},
		{"app.test", "https://app.test:8443", false},
		{"app.test:8443", "https://app.test", false},
		{"http://app.test", "https://app.test", false},
		{"app.test", "http://app.test", false},
		{"*.app.test", "https://login.app.test", false},
		{".app.test", "https://app.test", false},
		{"login.app.test", "https://app.test", false},
		{"app.test", "https://login.app.test", false},
		{"evil.test", "https://app.test", false},
		{"app.test/path", "https://app.test", false},
		{"app.test", "", false},
	} {
		if got := ownSite(c.site, c.origin); got != c.own {
			t.Errorf("ownSite(%q, %q) = %v, want %v", c.site, c.origin, got, c.own)
		}
	}
	svc, v, _, _ := review10Service(t)
	openTestRequest(svc, "sr_mixed", "MIXED_PASS", []string{"*.app.test", "login.app.test", "app.test"}, time.Now().Add(time.Hour))
	if _, _, err := svc.ProvideSecret("sr_mixed", []byte("Typed-By-Person-5512"), nil); err != nil {
		t.Fatal(err)
	}
	m, err := v.Describe("MIXED_PASS")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(m.Domains, ",") != "app.test" {
		t.Errorf("an answer that named no sites stored %v; only the page's own origin may be taken", m.Domains)
	}
}
