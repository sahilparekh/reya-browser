package runtime

import (
	"slices"
	"testing"
)

// Requested sites are kept, and shown to the person, with their hosts in ASCII form: a host
// written in another script to look like a known one shows as the xn-- name it really is.
func TestRequestSitesShowASCIIHosts(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"аpple.com", "xn--pple-43d.com"}, // Cyrillic a
		{"Bücher.de", "xn--bcher-kva.de"},
		{"*.bücher.de", "*.xn--bcher-kva.de"},
		{".bücher.de", ".xn--bcher-kva.de"},
		{"https://bücher.de:8443", "https://xn--bcher-kva.de:8443"},
		{"APP.test", "app.test"},
		{"app.test:8443", "app.test:8443"},
		{"http://app.test", "http://app.test"},
	} {
		got, err := requestSites([]string{c.in})
		if err != nil || !slices.Equal(got, []string{c.want}) {
			t.Errorf("requestSites(%q) = %v, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"app.test/path", "user@app.test", "ftp://app.test", "*", "*.com", "a*.app.test", "app.test?x=1"} {
		if got, err := requestSites([]string{bad}); err == nil {
			t.Errorf("requestSites(%q) = %v, want refused", bad, got)
		}
	}
}
