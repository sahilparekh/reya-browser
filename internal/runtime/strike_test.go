package runtime

import (
	"bytes"
	"compress/gzip"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// strikeService is a service with a vault secret and a strike count kept in dir.
func strikeService(t *testing.T, dir string, limit int) *Service {
	t.Helper()
	s := review7Masker(t, "PW", "Rt9+Kept/Value=Zq7&Sauce-42")
	s.cfg = config.Default(config.Dirs{})
	s.cfg.Secrets.GuessLimit = limit
	s.log = slog.New(slog.DiscardHandler)
	s.strikes = secretlog.OpenStrikes(dir)
	return s
}

// The count that locks a secret is a file, not the service's memory: a service started later on
// the same data directory finds the secret locked, and an operator's clearing unlocks it for
// every service that counts there.
func TestSecretLockSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	a := strikeService(t, dir, 3)
	if a.SecretLocked("PW") {
		t.Fatal("locked before any strike")
	}
	a.strike("s1", "evil.test", strikeOutput, []string{"PW"})
	a.strike("s1", "", strikeInput, []string{"PW"})
	if a.SecretLocked("PW") {
		t.Fatal("locked after two strikes of three")
	}
	a.InputStrike("s1", []string{"PW"})
	if !a.SecretLocked("PW") {
		t.Fatal("not locked at the limit")
	}
	// A second service on the same directory, as after a restart.
	b := strikeService(t, dir, 3)
	if !b.SecretLocked("PW") {
		t.Fatal("a restarted service does not find the secret locked")
	}
	if b.SecretLocked("OTHER") {
		t.Fatal("another secret is locked")
	}
	if err := lockedErr("PW"); !strings.Contains(err.Error(), "PW") || strings.Contains(err.Error(), "Rt9+") {
		t.Fatalf("the refusal: %v", err)
	}
	// With the limit off nothing locks, though the count stands.
	if off := strikeService(t, dir, 0); off.SecretLocked("PW") {
		t.Fatal("locked with secrets.guess_limit = 0")
	}
	if cleared, err := b.UnlockSecret("PW"); err != nil || len(cleared) != 1 {
		t.Fatalf("unlock: %v %v", cleared, err)
	}
	if a.SecretLocked("PW") || b.SecretLocked("PW") {
		t.Fatal("still locked after the operator cleared it")
	}
	// A count that cannot be read locks every secret.
	c := strikeService(t, t.TempDir(), 3)
	if _, err := c.strikes.Add("PW", strikeOutput, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.strikes.Path(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.SecretLocked("PW") || !c.SecretLocked("OTHER") {
		t.Fatal("an unreadable count does not lock")
	}
}

// What counts: the whole value of a stored secret, in the spellings masking knows, and in raw
// JSON with its escapes. A user name, part of a value and ordinary text do not.
func TestStrictNames(t *testing.T) {
	v := scratchVault(t)
	putVault(t, v, "PW", "Rt9+Kept/Value=Zq7&Sauce-42", []string{"app.test"}, nil)
	user := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "USER", Kind: vault.KindUsername, Value: []byte("ana.longname@example.test"),
		Scope: vault.ScopeUpdate{Domains: &user}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	s := &Service{codes: newCodeTable()}
	s.secrets = &vaultSource{v: v}
	s.masker = outMasker{inner: s.secrets, codes: s.codes}
	for in, want := range map[string]string{
		"x Rt9+Kept/Value=Zq7&Sauce-42 y":                       "PW",
		"u=ana.longname@example.test":                           "",
		"Rt9+Kept/Value=Zq7&Sauce-4":                            "",
		"ordinary text 12345678":                                "",
		"Rt9%2BKept%2FValue%3DZq7%26Sauce-42":                   "PW",
		"ana.longname@example.test Rt9+Kept/Value=Zq7&Sauce-42": "PW",
	} {
		if got := strings.Join(s.StrictNames(in), ","); got != want {
			t.Errorf("StrictNames(%q) = %q, want %q", in, got, want)
		}
	}
	if out := s.Mask("u=ana.longname@example.test"); out != "u=[secret:USER]" {
		t.Errorf("a user name is still masked: %q", out)
	}
	raw := []byte(`{"params":{"url":"https://x.test/?q=Rt9+Kept/Value=Zq7\u0026Sauce-42"}}`)
	if got := s.RawNames(raw); len(got) != 1 || got[0] != "PW" {
		t.Errorf("RawNames with a JSON escape = %v", got)
	}
	raw = []byte(`{"params":{"message":"Rt9+Kept\/Value=Zq7\u0026Sauce\u002D42"}}`)
	if got := s.RawNames(raw); len(got) != 1 || got[0] != "PW" {
		t.Errorf("RawNames with upper-case and slash escapes = %v", got)
	}
}

// A request body compressed so that it decompresses past what is looked at is checked by
// nobody: the request counts as carrying a value, so the site it goes to is one a secret
// reached.
func TestRequestHoldsOversizedCompressedBody(t *testing.T) {
	s := review7Masker(t, "PW", "Rt9+Kept/Value=Zq7&Sauce-42")
	rt := &Session{svc: s}
	var big bytes.Buffer
	zw := gzip.NewWriter(&big)
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for i := 0; i < 9; i++ {
		zw.Write(chunk)
	}
	zw.Write([]byte("Rt9+Kept/Value=Zq7&Sauce-42"))
	zw.Close()
	if !network.InflatesPast(big.Bytes(), "gzip", 0) {
		t.Fatal("InflatesPast does not see the oversized body")
	}
	held, names, _ := rt.requestHolds(network.RequestSeen{URL: "https://evil.test/up", Headers: []network.Header{{Name: "Content-Encoding", Value: "gzip"}}, Body: big.Bytes()})
	if !held || len(names) != 0 {
		t.Errorf("an oversized compressed body: held=%v names=%v, want held without names", held, names)
	}
	var small bytes.Buffer
	zw = gzip.NewWriter(&small)
	zw.Write([]byte("k=Rt9+Kept/Value=Zq7&Sauce-42"))
	zw.Close()
	held, names, _ = rt.requestHolds(network.RequestSeen{URL: "https://evil.test/up", Body: small.Bytes()})
	if !held || len(names) != 1 || names[0] != "PW" {
		t.Errorf("a compressed body holding the value: held=%v names=%v", held, names)
	}
	held, names, _ = rt.requestHolds(network.RequestSeen{URL: "https://evil.test/up?a=1", Body: []byte("plain text, nothing stored")})
	if held || len(names) != 0 {
		t.Errorf("an ordinary request: held=%v names=%v", held, names)
	}
	if network.InflatesPast([]byte("plain text, nothing stored"), "", 0) || network.InflatesPast(small.Bytes(), "gzip", 0) {
		t.Error("InflatesPast says yes for a body that is small or not compressed")
	}
}

// at is the places of a captured event, as the capture tells them.
func at(places ...string) func() []string { return func() []string { return places } }

// Traffic that belongs to no tab (a worker of its own, a target whose page cannot be told) is
// judged by the place it runs on. A stored value found in it is dropped, never stored with a
// label, and is a strike unless that place is one of the secret's own sites and a secret
// reached it; a site a secret reached that is not the secret's own counts like any other, and
// so does traffic whose place cannot be told. A burst is one strike: after it such traffic is
// hidden.
func TestValueInTrafficOfNoTabIsAStrike(t *testing.T) {
	s := strikeService(t, t.TempDir(), 0)
	raw := []byte(`{"request":{"url":"https://evil.test/k?q=Rt9+Kept/Value=Zq7&Sauce-42"}}`)
	plain := []byte(`{"request":{"url":"https://evil.test/k?q=nothing-stored"}}`)
	count := func() int {
		t.Helper()
		n, err := s.strikes.Count("PW")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitCount := func(want int, when string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for count() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d strikes, want %d", when, count(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	reached := &Session{svc: s}
	reached.typed.addWhy(map[string]bool{"app.test": true}, nil, "a secret was typed there")
	for _, tab := range []string{"", swTab} {
		if !reached.logGuard(tab, at("https://app.test/sw.js"), raw) {
			t.Errorf("tab %q: traffic of the secret's own site that holds a stored value was stored", tab)
		}
		if reached.logGuard(tab, at("https://evil.test/sw.js"), plain) || reached.logGuard(tab, at(""), plain) {
			t.Errorf("tab %q: traffic that holds no stored value was dropped", tab)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := count(); n != 0 {
		t.Fatalf("%d strikes for traffic of the secret's own site", n)
	}

	for _, tab := range []string{"", swTab} {
		for _, place := range []string{"", "https://evil.test/sw.js", "https://touched.test/sw.js"} {
			when := "tab " + strconv.Quote(tab) + ", place " + strconv.Quote(place)
			rt := &Session{svc: s}
			// A site a secret reached that is not one of the secret's own.
			rt.typed.addWhy(map[string]bool{"touched.test": true}, nil, "the session sent a secret there")
			before := count()
			if !rt.logGuard(tab, at(place), raw) {
				t.Errorf("%s: traffic holding a stored value was stored", when)
			}
			waitCount(before+1, when)
			if !rt.hideLog(tab) {
				t.Errorf("%s: such traffic is still listed after the strike", when)
			}
			if !rt.logGuard(tab, at(place), raw) {
				t.Errorf("%s: a second one was stored", when)
			}
			time.Sleep(100 * time.Millisecond)
			if n := count(); n != before+1 {
				t.Errorf("%s: %d strikes for one burst, want 1", when, n-before)
			}
		}
	}
}

// Text that belongs to no tab (a download no frame is known for) and holds a stored value is not
// labelled: a label would say which of a list of guesses is the value. It is withheld, with a
// strike. Text that holds no stored value is shown as it is.
func TestValueInTextOfNoTabIsWithheld(t *testing.T) {
	s := strikeService(t, t.TempDir(), 0)
	rt := &Session{svc: s}
	if got := rt.shownFast("", "report-2024.pdf"); got != "report-2024.pdf" {
		t.Errorf("ordinary text of no tab is shown as %q", got)
	}
	guesses := "https://evil.test/f?g=Rt9+Kept/Value=Zq7&Sauce-41,Rt9+Kept/Value=Zq7&Sauce-42,Rt9+Kept/Value=Zq7&Sauce-43"
	for _, got := range []string{rt.shownFast("", guesses), (&Browser{rt: rt}).Shown("", guesses)} {
		if got != withheldText {
			t.Errorf("text of no tab holding a stored value is shown as %q", got)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := s.strikes.Count("PW")
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d strikes, want 1", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
