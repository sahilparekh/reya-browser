package runtime

import "testing"

func TestSiteOf(t *testing.T) {
	for _, c := range []struct {
		origin, site string
		ok           bool
	}{
		{"https://login.example.co.uk:8443", "https://example.co.uk", true},
		{"https://app.test", "https://app.test", true},
		{"https://a.app.test", "https://app.test", true},
		{"http://app.test", "http://app.test", true}, // another scheme is another site
		{"http://127.0.0.1:8080", "http://127.0.0.1", true},
		{"http://localhost:3000", "http://localhost", true},
		{"https://user.github.io", "https://user.github.io", true}, // a public suffix splits sites
		{"null", "", true},
		{"", "", true},
		{"data:text/html,x", "", true},
		{"file:///tmp/x.html", "file://", true},
		{"::not a url", "", false},
	} {
		site, ok := siteOf(c.origin)
		if site != c.site || ok != c.ok {
			t.Errorf("siteOf(%q) = %q, %v; want %q, %v", c.origin, site, ok, c.site, c.ok)
		}
	}
}
