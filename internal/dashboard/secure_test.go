package dashboard

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Over HTTPS (the listener's own, or a trusted proxy's the API server vouches for), the
// dashboard expects an https Origin and lets the page open wss:// connections.
func TestSecureRequests(t *testing.T) {
	plain := httptest.NewRequest("GET", "http://127.0.0.1:9333/ui/", nil)
	if isSecure(plain) || !strings.Contains(csp(plain), "ws://127.0.0.1:9333") {
		t.Fatalf("plain: %s", csp(plain))
	}
	plain.Header.Set("Origin", "http://127.0.0.1:9333")
	if !sameOrigin(plain) {
		t.Fatal("plain origin refused")
	}
	tlsReq := httptest.NewRequest("GET", "https://browser.example:9333/ui/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	proxied := WithSecure(httptest.NewRequest("GET", "http://browser.example:9333/ui/", nil))
	for _, r := range []struct {
		name string
		r    *http.Request
	}{{"tls", tlsReq}, {"proxied", proxied}} {
		if !isSecure(r.r) || !strings.Contains(csp(r.r), "wss://browser.example:9333") {
			t.Fatalf("%s: %s", r.name, csp(r.r))
		}
		r.r.Header.Set("Origin", "http://browser.example:9333")
		if sameOrigin(r.r) {
			t.Fatalf("%s: an http Origin passed over HTTPS", r.name)
		}
		r.r.Header.Set("Origin", "https://browser.example:9333")
		if !sameOrigin(r.r) {
			t.Fatalf("%s: the https Origin was refused", r.name)
		}
	}
}
