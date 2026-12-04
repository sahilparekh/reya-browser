package vault

import (
	"testing"
)

func TestParsePattern(t *testing.T) {
	ok := map[string]string{
		"app.test":                  "app.test",
		"App.Test.":                 "app.test",
		" *.app.test ":              "*.app.test",
		".app.test":                 ".app.test",
		"https://app.test/":         "app.test",
		"HTTP://app.test":           "http://app.test",
		"http://*.app.test:8080":    "http://*.app.test:8080",
		"app.test:8443":             "app.test:8443",
		"Bücher.example":            "xn--bcher-kva.example",
		"localhost":                 "localhost",
		"127.0.0.1":                 "127.0.0.1",
		"[::1]:8443":                "[::1]:8443",
		"::1":                       "[::1]",
		"*.app.github.io":           "*.app.github.io",
		"*":                         "*",
		"sub.app.co.uk":             "sub.app.co.uk",
		"*.app.co.uk":               "*.app.co.uk",
		"intranet":                  "intranet",
		"login.microsoftonline.com": "login.microsoftonline.com",
	}
	for in, want := range ok {
		p, err := ParsePattern(in)
		if err != nil {
			t.Errorf("ParsePattern(%q): %v", in, err)
			continue
		}
		if p.String() != want {
			t.Errorf("ParsePattern(%q) = %q, want %q", in, p.String(), want)
		}
	}
	bad := []string{
		"", "*.com", ".com", "*.co.uk", ".co.uk", "com", "co.uk", "github.io", "*.github.io",
		"*.test", ".test", "*.localhost", "a.*.test", "*app.test", "app*.test", "**.app.test",
		"*.127.0.0.1", ".10.0.0.1", "ftp://app.test", "app.test/login", "app.test?x=1",
		"user@app.test", "app.test:0", "app.test:99999", "app.test:", "[::1", "[fe80::1%en0]",
		"a..b.test", "-bad-.test", "app test",
	}
	for _, in := range bad {
		if p, err := ParsePattern(in); err == nil {
			t.Errorf("ParsePattern(%q) = %q, want error", in, p.String())
		} else {
			wantCode(t, err, CodeScopeInvalid)
		}
	}
}

// TestDomainMatrix: exact, apex-and-subdomain and
// subdomain-only patterns, scheme and port opt-ins, against origins.
func TestDomainMatrix(t *testing.T) {
	const (
		Y = Matched
		N = NoMatch
		I = Insecure
	)
	origins := []string{
		"https://app.test",           // 0
		"https://sub.app.test",       // 1
		"https://a.b.app.test",       // 2
		"http://app.test",            // 3
		"https://evil.test",          // 4
		"https://sub.evil.test",      // 5
		"https://app.test.evil.test", // 6
		"https://evilapp.test",       // 7
		"https://app.test:8443",      // 8
		"http://sub.app.test",        // 9
		"https://APP.TEST.",          // 10 normalized
	}
	matrix := []struct {
		pattern string
		want    []MatchResult
	}{
		//                       0  1  2  3  4  5  6  7  8  9  10
		{"app.test", []MatchResult{Y, N, N, I, N, N, N, N, Y, N, Y}},
		{".app.test", []MatchResult{Y, Y, Y, I, N, N, N, N, Y, I, Y}},
		{"*.app.test", []MatchResult{N, Y, Y, N, N, N, N, N, N, I, N}},
		{"http://app.test", []MatchResult{Y, N, N, Y, N, N, N, N, Y, N, Y}},
		{"http://.app.test", []MatchResult{Y, Y, Y, Y, N, N, N, N, Y, Y, Y}},
		{"app.test:8443", []MatchResult{N, N, N, N, N, N, N, N, Y, N, N}},
		{"*", []MatchResult{Y, Y, Y, I, Y, Y, Y, Y, Y, I, Y}},
	}
	parsed := make([]Origin, len(origins))
	for i, s := range origins {
		o, err := ParseOrigin(s)
		if err != nil {
			t.Fatalf("ParseOrigin(%q): %v", s, err)
		}
		parsed[i] = o
	}
	for _, row := range matrix {
		p := MustParsePattern(row.pattern)
		for i, o := range parsed {
			if got := p.Match(o); got != row.want[i] {
				t.Errorf("pattern %q vs %q = %d, want %d", row.pattern, origins[i], got, row.want[i])
			}
		}
	}
}

func TestOriginLoopbackAndIP(t *testing.T) {
	cases := []struct {
		pattern, origin string
		want            MatchResult
	}{
		{"localhost", "http://localhost:3000", Matched}, // loopback http is fine without opt-in
		{"127.0.0.1", "http://127.0.0.1:8080", Matched},
		{"[::1]", "http://[::1]:9000", Matched},
		{"10.0.0.5", "http://10.0.0.5", Insecure},
		{"10.0.0.5", "https://10.0.0.5", Matched},
		{"10.0.0.5", "https://10.0.0.6", NoMatch},
		{".app.test", "https://10.0.0.5", NoMatch},
		{"xn--bcher-kva.example", "https://bücher.example", Matched},
	}
	for _, c := range cases {
		o, err := ParseOrigin(c.origin)
		if err != nil {
			t.Fatalf("ParseOrigin(%q): %v", c.origin, err)
		}
		if got := MustParsePattern(c.pattern).Match(o); got != c.want {
			t.Errorf("%q vs %q = %d, want %d", c.pattern, c.origin, got, c.want)
		}
	}
	for _, s := range []string{"", "null", "about:blank", "data:text/html,x", "file:///etc/passwd", "blob:https://app.test/x", "chrome-extension://abc", "https://", "https://app.test:0"} {
		if _, err := ParseOrigin(s); err == nil {
			t.Errorf("ParseOrigin(%q) accepted an opaque or invalid origin", s)
		}
	}
	o, _ := ParseOrigin("https://user:pw@App.Test:443/login?x=1#y")
	if o.String() != "https://app.test" {
		t.Errorf("origin of a full URL = %q", o.String())
	}
}

func TestParsePatternsList(t *testing.T) {
	ps, err := ParsePatterns([]string{"b.test", "a.test", "B.TEST", "*.a.test"})
	if err != nil {
		t.Fatal(err)
	}
	got := patternStrings(ps)
	want := []string{"*.a.test", "a.test", "b.test"}
	if !slicesEqual(got, want) {
		t.Errorf("ParsePatterns = %v, want %v", got, want)
	}
	if _, err := ParsePatterns([]string{"*", "a.test"}); err == nil {
		t.Error(`"*" combined with a pattern was accepted`)
	}
}
