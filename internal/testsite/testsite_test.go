package testsite

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func get(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestServesDefaultFixturesOverHTTPAndHTTPS(t *testing.T) {
	s := Start(t)
	c := s.Client()
	for _, u := range []string{"http://app.test/", "https://app.test/", "https://idp.test/", "https://evil.test/"} {
		code, body := get(t, c, u)
		host := strings.Split(strings.SplitN(u, "://", 2)[1], "/")[0]
		if code != 200 || !strings.Contains(body, "<h1>"+host+"</h1>") {
			t.Errorf("%s: status %d, body %q", u, code, body)
		}
	}
}

func TestHostsAreIsolated(t *testing.T) {
	s := Start(t, WithFiles(fstest.MapFS{
		"app.test/only-app.txt":   {Data: []byte("app")},
		"evil.test/only-evil.txt": {Data: []byte("evil")},
	}))
	c := s.Client()
	if code, body := get(t, c, "https://app.test/only-app.txt"); code != 200 || body != "app" {
		t.Fatalf("app file: %d %q", code, body)
	}
	if code, _ := get(t, c, "https://evil.test/only-app.txt"); code != 404 {
		t.Fatalf("evil.test must not serve app.test files, got %d", code)
	}
	if code, _ := get(t, c, "https://app.test/../evil.test/only-evil.txt"); code == 200 {
		t.Fatal("path traversal across hosts must not succeed")
	}
	// A host with no fixture folder and no handlers is a 404, not an error.
	if code, _ := get(t, c, "http://nothing.test/"); code != 404 {
		t.Fatalf("unknown .test host: got %d, want 404", code)
	}
}

func TestDynamicHandlersTakePrecedence(t *testing.T) {
	s := Start(t, WithFiles(fstest.MapFS{"app.test/api/me": {Data: []byte("static")}}))
	s.HandleFunc("app.test", "/api/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Host", r.Host)
		io.WriteString(w, "dynamic")
	})
	s.HandleFunc("idp.test", "POST /token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	c := s.Client()

	resp, err := c.Get("https://app.test/api/me")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "dynamic" || resp.Header.Get("X-Seen-Host") != "app.test" {
		t.Fatalf("got body %q host %q", body, resp.Header.Get("X-Seen-Host"))
	}

	// The handler is bound to its host: the same path on another host is not served by it.
	if code, _ := get(t, c, "https://evil.test/api/me"); code != 404 {
		t.Fatalf("handler leaked to another host: %d", code)
	}
	resp, err = c.Post("https://idp.test/token", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /token: %d", resp.StatusCode)
	}
}

func TestProxyRefusesNonTestHosts(t *testing.T) {
	s := Start(t)
	c := s.Client()
	// Plain HTTP to a real-looking host: the proxy answers 403 itself.
	if code, _ := get(t, c, "http://example.com/"); code != http.StatusForbidden {
		t.Fatalf("http://example.com via proxy: got %d, want 403", code)
	}
	// HTTPS: CONNECT is refused, so the request fails without any outbound connection.
	if _, err := c.Get("https://example.com/"); err == nil {
		t.Fatal("CONNECT to a non-.test host must fail")
	}
	// Non-default ports are refused so fixtures stay port-free.
	if code, _ := get(t, c, "http://app.test:8080/"); code != http.StatusBadGateway {
		t.Fatalf("http://app.test:8080: got %d, want 502", code)
	}
}

func TestWildcardAndExtraHosts(t *testing.T) {
	s := Start(t, WithHosts("shop.test"), WithFiles(fstest.MapFS{
		"staging.app.test/index.html": {Data: []byte("staging")},
		"shop.test/index.html":        {Data: []byte("shop")},
	}))
	c := s.Client()
	for u, want := range map[string]string{"https://staging.app.test/": "staging", "https://shop.test/": "shop"} {
		if code, body := get(t, c, u); code != 200 || body != want {
			t.Errorf("%s: %d %q", u, code, body)
		}
	}
	// A host the certificate does not cover fails TLS verification.
	if _, err := c.Get("https://uncovered.test/"); err == nil {
		t.Fatal("expected a certificate error for a host outside the SAN list")
	}
}

func TestRejectsNonTestHostOption(t *testing.T) {
	if _, err := New(WithHosts("example.com"), WithFiles(fstest.MapFS{})); err == nil {
		t.Fatal("hosts outside .test must be rejected")
	}
}

func TestChromeFlags(t *testing.T) {
	s := Start(t)
	flags := strings.Join(s.ChromeFlags(), " ")
	if !strings.Contains(flags, "--proxy-server=http://127.0.0.1:") {
		t.Errorf("missing proxy flag: %s", flags)
	}
	// base64 of a SHA-256 digest is 44 characters ending in "=".
	if !regexp.MustCompile(`--ignore-certificate-errors-spki-list=[A-Za-z0-9+/]{43}=`).MatchString(flags) {
		t.Errorf("bad SPKI flag: %s", flags)
	}
}

func TestIndexRedirectsToDirectory(t *testing.T) {
	s := Start(t)
	resp, err := s.Client().Get("https://app.test/index.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "./" {
		t.Fatalf("got %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestNoStoreOnStaticFiles(t *testing.T) {
	s := Start(t)
	resp, err := s.Client().Get("https://app.test/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
}
