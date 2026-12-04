package proxy

import (
	"errors"
	"strings"
	"testing"
)

func TestParseSpec(t *testing.T) {
	for _, tc := range []struct {
		raw, addr, info, origin, shown string
		scheme                         Scheme
	}{
		{"http://proxy.example:8080", "proxy.example:8080", "", "http://proxy.example:8080", "http://proxy.example:8080", SchemeHTTP},
		{" HTTP://proxy.example ", "proxy.example:80", "", "http://proxy.example:80", "http://proxy.example:80", SchemeHTTP},
		{"https://proxy.example", "proxy.example:443", "", "https://proxy.example:443", "https://proxy.example:443", SchemeHTTPS},
		{"socks5h://[::1]:1080/", "[::1]:1080", "", "http://[::1]:1080", "socks5h://[::1]:1080", SchemeSOCKS5H},
		{"http://<secret>PX</secret>@proxy.example:8080", "proxy.example:8080", "<secret>PX</secret>",
			"http://proxy.example:8080", "http://***@proxy.example:8080", SchemeHTTP},
		{"socks5://<secret>PX.username</secret>:<secret>PX.password</secret>@10.0.0.1:1080", "10.0.0.1:1080",
			"<secret>PX.username</secret>:<secret>PX.password</secret>", "http://10.0.0.1:1080", "socks5://***@10.0.0.1:1080", SchemeSOCKS5},
	} {
		s, err := ParseSpec(tc.raw)
		if err != nil {
			t.Errorf("%q: %v", tc.raw, err)
			continue
		}
		if s.Scheme != tc.scheme || s.Addr != tc.addr || s.UserInfo != tc.info || s.Origin() != tc.origin || s.String() != tc.shown {
			t.Errorf("%q: got %+v origin %s shown %s", tc.raw, s, s.Origin(), s.String())
		}
		back, err := ParseSpec(s.Template())
		if err != nil || back != s {
			t.Errorf("%q: the template %q does not parse back: %+v %v", tc.raw, s.Template(), back, err)
		}
		if s.HasCredentials() != (tc.info != "") {
			t.Errorf("%q: HasCredentials = %v", tc.raw, s.HasCredentials())
		}
	}
}

func TestParseSpecRefuses(t *testing.T) {
	for _, raw := range []string{
		"", "proxy.example:8080", "ftp://proxy.example", "direct", "direct://", "http://", "http://proxy.example/path",
		"http://proxy.example?q=1", "http://@proxy.example", "http://proxy.example:99999",
	} {
		if _, err := ParseSpec(raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
	// Credentials written out are refused, and no error repeats them.
	for _, raw := range []string{
		"http://alice:hunter2@proxy.example:8080",
		"http://alice@proxy.example:8080",
		"http://<secret>PX</secret>:hunter2@proxy.example:8080",
		"http://hunter2:<secret>PX</secret>@proxy.example:8080",
		"socks5://<secret>A</secret>:<secret>B</secret>:<secret>C</secret>@proxy.example",
		"http://x<secret>PX</secret>@proxy.example",
	} {
		_, err := ParseSpec(raw)
		if !errors.Is(err, ErrLiteralCredentials) {
			t.Errorf("%q: err = %v, want ErrLiteralCredentials", raw, err)
		}
		if err != nil && (strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "alice")) {
			t.Errorf("%q: the error shows the credentials: %v", raw, err)
		}
	}
}

func TestSpecUpstream(t *testing.T) {
	s, err := ParseSpec("http://<secret>PX</secret>@proxy.example:8080")
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.Upstream("alice", "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if !u.HasCredentials() || u.Addr() != "proxy.example:8080" || strings.Contains(u.String(), "hunter2") {
		t.Errorf("upstream %v", u)
	}
	plain, _ := ParseSpec("http://proxy.example:8080")
	if u, err := plain.Upstream("alice", "hunter2"); err != nil || u.HasCredentials() {
		t.Errorf("a spec without credentials took some: %v %v", u, err)
	}
}

// An upstream URL that is refused never has its path, query or fragment (where a password may
// have been put) or its credentials echoed in the error.
func TestParseUpstreamErrorsHideCredentials(t *testing.T) {
	for _, raw := range []string{
		"http://proxy.test:8080/?password=Sup3rSecret",
		"http://user:Sup3rSecret@proxy.test:8080/#Sup3rSecret",
		"socks5://proxy.test:1080/Sup3rSecret",
		"http://pro xy.test/?p=Sup3rSecret",
		"ftp://user:Sup3rSecret@proxy.test/?p=Sup3rSecret",
		"http://proxy.test:99999?p=Sup3rSecret",
	} {
		_, err := ParseUpstream(raw)
		if err == nil {
			t.Errorf("%s: accepted", raw)
			continue
		}
		if strings.Contains(err.Error(), "Sup3rSecret") {
			t.Errorf("the error echoes the password: %v", err)
		}
	}
}
