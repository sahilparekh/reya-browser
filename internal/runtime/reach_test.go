package runtime

import "testing"

func TestSiteOf(t *testing.T) {
	for _, c := range []struct {
		origin, site string
		ok           bool
	}{
		{"https://login.example.co.uk:8443", "example.co.uk", true},
		{"https://app.test", "app.test", true},
		{"https://a.app.test", "app.test", true},
		{"http://app.test:8080", "app.test", true}, // scheme and port do not split a site
		{"HTTPS://App.Test.", "app.test", true},    // case and a trailing dot
		{"wss://chat.example.com", "example.com", true},
		{"http://127.0.0.1:8080", "127.0.0.1", true},
		{"http://[::1]:3000", "::1", true},
		{"http://localhost:3000", "localhost", true},
		{"https://user.github.io", "user.github.io", true}, // a public suffix splits sites
		{"https://bücher.example", "xn--bcher-kva.example", true},
		{"https://xn--bcher-kva.example", "xn--bcher-kva.example", true},
		{"blob:https://app.test/0b5e", "app.test", true},
		{"chrome://newtab/", "chrome://newtab", true},
		{"file:///tmp/x.html", "file://", true},
		{"null", "", false},
		{"", "", false},
		{"://", "", false},
		{"about:blank", "", false},
		{"about:srcdoc", "", false},
		{"data:text/html,x", "", false},
		{"javascript:void(0)", "", false},
		{"::not a url", "", false},
	} {
		site, ok := siteOf(c.origin)
		if site != c.site || ok != c.ok {
			t.Errorf("siteOf(%q) = %q, %v; want %q, %v", c.origin, site, ok, c.site, c.ok)
		}
	}
}

func TestFrameSite(t *testing.T) {
	for _, c := range []struct {
		name        string
		origin, url string
		top, opener bool
		site        string
		ok          bool
	}{
		{"real origin", "https://a.app.test", "https://a.app.test/x", true, false, "app.test", true},
		{"srcdoc inherits its creator's origin", "https://app.test", "about:srcdoc", false, false, "app.test", true},
		{"blob frame", "https://app.test", "blob:https://app.test/1", false, false, "app.test", true},
		{"data: child is opaque", "null", "data:text/html,x", false, false, "", false},
		{"sandboxed srcdoc", "null", "about:srcdoc", false, false, "", false},
		{"sandboxed page", "null", "https://ads.test/x", false, false, "", false},
		{"origin not read", "", "about:srcdoc", false, false, "", false},
		{"empty new tab", "null", "about:blank", true, false, "", true},
		{"top data: without opener", "null", "data:text/html,x", true, false, "", false},
		{"top data: with opener", "null", "data:text/html,x", true, true, "", true},
	} {
		site, ok := frameSite(c.origin, c.url, c.top, c.opener)
		if site != c.site || ok != c.ok {
			t.Errorf("%s: frameSite = %q, %v; want %q, %v", c.name, site, ok, c.site, c.ok)
		}
	}
}

func TestTaintSet(t *testing.T) {
	var ts taintSet
	if !ts.empty() || ts.hit(map[string]bool{"app.test": true}) != "" {
		t.Fatal("a new set is not empty")
	}
	ts.add(map[string]bool{"app.test": true, "": true})
	if ts.empty() {
		t.Fatal("empty after add")
	}
	if got := ts.hit(map[string]bool{"evil.test": true, "app.test": true}); got != "app.test" {
		t.Errorf("hit = %q", got)
	}
	if got := ts.hit(map[string]bool{"evil.test": true, "": true}); got != "" {
		t.Errorf("hit on an untainted site = %q", got)
	}
	ts.setAll()
	if got := ts.hit(map[string]bool{"evil.test": true}); got != "*" {
		t.Errorf("hit after setAll = %q", got)
	}
}
