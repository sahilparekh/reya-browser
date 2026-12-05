package dashboard

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Served over HTTPS (server.tls_cert, for dashboard.allow_remote), the sign-in cookie still has
// no Secure flag: a browser sends it to any plain-HTTP URL of the same host, on any port, where a
// network attacker reads it.
func TestReviewDashboardCookieNotSecureOverTLS(t *testing.T) {
	h := New(Options{Backend: &fakeBackend{}, AllowRemote: true, Version: "test"})
	srv := httptest.NewTLSServer(h)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	path, _ := h.NewLogin("")
	hc := srv.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	found := false
	for _, c := range res.Cookies() {
		if c.Name == CookieName {
			found = true
			if !c.Secure {
				t.Errorf("the dashboard cookie set over HTTPS has no Secure flag: %s", res.Header.Get("Set-Cookie"))
			}
		}
	}
	if !found {
		t.Fatalf("no cookie from sign-in: %d", res.StatusCode)
	}
}
