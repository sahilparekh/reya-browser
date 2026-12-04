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

func TestTaintSet(t *testing.T) {
	var ts taintSet
	if !ts.empty() || ts.hit(map[string]bool{"https://app.test": true}) != "" {
		t.Fatal("a new set is not empty")
	}
	ts.add(map[string]bool{"https://app.test": true, "": true})
	if ts.empty() {
		t.Fatal("empty after add")
	}
	if got := ts.hit(map[string]bool{"https://evil.test": true, "https://app.test": true}); got != "https://app.test" {
		t.Errorf("hit = %q", got)
	}
	if got := ts.hit(map[string]bool{"https://evil.test": true, "": true}); got != "" {
		t.Errorf("hit on an untainted site = %q", got)
	}
	ts.setAll()
	if got := ts.hit(map[string]bool{"https://evil.test": true}); got != "*" {
		t.Errorf("hit after setAll = %q", got)
	}
}
