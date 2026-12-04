package profile

import "testing"

func TestRegistrable(t *testing.T) {
	cases := map[string]string{
		"www.App.test.":     "app.test",
		"app.test":          "app.test",
		"sub.app.test":      "app.test",
		"a.b.example.co.uk": "example.co.uk",
		"example.co.uk":     "example.co.uk",
		".github.com":       "github.com",
		"gist.github.com":   "github.com",
		"localhost":         "localhost",
		"127.0.0.1":         "127.0.0.1",
		"co.uk":             "co.uk",
	}
	for in, want := range cases {
		got, err := Registrable(in)
		if err != nil || got != want {
			t.Errorf("Registrable(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", ".", "a b.com", "http://x.com"} {
		if got, err := Registrable(in); err == nil {
			t.Errorf("Registrable(%q) = %q, want an error", in, got)
		}
	}
}

func TestHostApplies(t *testing.T) {
	cases := []struct {
		host, domain string
		want         bool
	}{
		{"example.com", "example.com", true},
		{".example.com", "example.com", true},
		{".example.com", "www.example.com", true}, // parent-domain cookie is sent to the subdomain
		{"www.example.com", "example.com", true},  // the site's own subdomain
		{"a.www.example.com", "example.com", true},
		{"other.example.com", "www.example.com", false}, // sibling
		{"notexample.com", "example.com", false},        // look-alike suffix
		{"example.com.evil.test", "example.com", false},
		{"EXAMPLE.com.", "example.COM", true},
		{"", "example.com", false},
		{"example.com", "", false},
	}
	for _, c := range cases {
		if got := HostApplies(c.host, c.domain); got != c.want {
			t.Errorf("HostApplies(%q, %q) = %v, want %v", c.host, c.domain, got, c.want)
		}
	}
}
