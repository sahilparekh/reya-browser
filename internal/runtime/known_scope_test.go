package runtime

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const scopeKey = "k9Zr4TqLw8VbXn2Mc7Hd5Js3"

func TestOwnAddress(t *testing.T) {
	h, _ := newHost(t)
	s := &Service{secrets: h}
	set := func(id string, l ...HostSecret) {
		t.Helper()
		if err := h.Set(sid(id), l); err != nil {
			t.Fatal(err)
		}
	}
	set("work", HostSecret{Name: "KEY", Value: scopeKey, Domains: []string{"app.test"}})
	names := []string{"KEY"}
	at := func(want bool, when, u string) {
		t.Helper()
		if got := s.OwnAddress(u, names); got != want {
			t.Errorf("%s: %s = %v", when, u, got)
		}
	}
	const own = "https://app.test/login?k=" + scopeKey
	at(true, "handed over", own)
	at(false, "another site", "https://evil.test/?k="+scopeKey)
	at(false, "plain http", "http://app.test/?k="+scopeKey)
	at(false, "a login part", "https://u@app.test/?k="+scopeKey)
	at(false, "a script", "javascript:'"+scopeKey+"'")
	h.Forget(sid("work"))
	at(true, "forgotten", own)
	// The same name with another scope: which value was found is not told, so both must agree.
	set("other", HostSecret{Name: "KEY", Value: "p3Xs8RnYw5KdBv7Qm2Gf9Lt4", Domains: []string{"evil.test"}})
	at(false, "two scopes", own)
	if s.OwnAddress(own, []string{"NONE"}) || s.OwnAddress(own, nil) {
		t.Error("a name nobody has")
	}
}

// A user name another session was handed can be typed as it is on its own site, not elsewhere,
// also once that session has closed.
func TestUserNameOfAnotherSessionOnItsOwnSite(t *testing.T) {
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "USER", Kind: "username", Value: "sam@app.test", Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	rt := &Session{name: "other", svc: &Service{secrets: h}}
	for _, when := range []string{"held", "forgotten"} {
		if err := rt.checkPlaintext([]string{"https://app.test"}, "sam@app.test"); err != nil {
			t.Errorf("%s: refused on its own site: %v", when, err)
		}
		if err := rt.checkPlaintext([]string{"https://evil.test"}, "sam@app.test"); action.CodeOf(err) != vault.CodePlaintextDenied {
			t.Errorf("%s: on another site: %v", when, err)
		}
		h.Forget(sid("work"))
	}
}
