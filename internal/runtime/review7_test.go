package runtime

import (
	"fmt"
	"strings"
	"testing"
)

// review7: the service's output masker (whole values of the sources, then the one-time codes
// typed in live sessions), and the storage keys kept in a profile's marks file.

// review7Masker returns a service whose masker knows value (named name) in the vault.
func review7Masker(t *testing.T, name, value string) *Service {
	t.Helper()
	v := scratchVault(t)
	putVault(t, v, name, value, []string{"app.test"}, nil)
	s := &Service{codes: newCodeTable()}
	s.secrets = &vaultSource{v: v}
	s.masker = outMasker{inner: s.secrets, codes: s.codes}
	return s
}

// Only a whole value is hidden. Text that holds a start or an end of a typed value, of any
// length, in any spelling, comes out as it went in: nothing an agent writes can be tested
// against part of a value, however many guesses one text holds.
func TestReviewNoPartOfAValueIsLabelled(t *testing.T) {
	const v = "Rt9+Kept/Value=Zq7&Sauce-42"
	s := review7Masker(t, "PW", v)
	rs := []rune(v)
	for n := 1; n < len(rs); n++ {
		for _, part := range []string{string(rs[:n]), string(rs[len(rs)-n:])} {
			for _, in := range []string{part, "x " + part + " y", strings.ToUpper(part), `{"k":"` + part + `"}`} {
				if out := s.Mask(in); out != in {
					t.Fatalf("a %d-character part of the value changed %q into %q", n, in, out)
				}
				if names := s.strictNames([]byte(in)); len(names) != 0 {
					t.Fatalf("a %d-character part of the value counts as the value: %v", n, names)
				}
			}
		}
	}
	// Ten thousand guesses at the last four characters, the right one among them, and the
	// same list without it: both come out unchanged.
	var with, without strings.Builder
	for i := 0; i < 10000; i++ {
		g := fmt.Sprintf("%04d ", i)
		without.WriteString(g)
		with.WriteString(g)
	}
	with.WriteString("e-42 Rt9+ ")
	if out := s.Mask(with.String()); out != with.String() {
		t.Error("a list of guesses holding the value's start and end was changed")
	}
	if out := s.Mask(without.String()); out != without.String() {
		t.Error("a list of guesses was changed")
	}
	// The whole value is hidden, and a one-time code typed in a session is hidden whole too,
	// without counting as a stored value.
	if out := s.Mask("x " + v + " y"); out != "x [secret:PW] y" {
		t.Errorf("whole value: got %q", out)
	}
	s.codes.add("s1", "OTP", "492817")
	if out := s.Mask("code 492817 sent"); out != "code [secret:OTP] sent" {
		t.Errorf("code: got %q", out)
	}
	if names := s.strictNames([]byte("code 492817 sent")); len(names) != 0 {
		t.Errorf("a one-time code counts as a stored value: %v", names)
	}
	if out := s.Mask("code 4928 sent"); out != "code 4928 sent" {
		t.Errorf("part of a code: got %q", out)
	}
	s.codes.drop("s1")
	if out := s.Mask("code 492817 sent"); out != "code 492817 sent" {
		t.Errorf("a code of a closed session: got %q", out)
	}
}

// When one secret's value holds another's name, the whole-value label keeps its name.
func TestReviewWholeValueLabelKeepsItsName(t *testing.T) {
	v := scratchVault(t)
	putVault(t, v, "TOKEN", "Vault-Token-Value-1", []string{"app.test"}, nil)
	putVault(t, v, "PW", "TOKEN-9931-xyz", []string{"app.test"}, nil)
	s := &Service{codes: newCodeTable()}
	s.secrets = &vaultSource{v: v}
	s.masker = outMasker{inner: s.secrets, codes: s.codes}
	if out := s.Mask("a=Vault-Token-Value-1"); out != "a=[secret:TOKEN]" {
		t.Errorf("got %q; want %q", out, "a=[secret:TOKEN]")
	}
}

// Storage keys in a marks file are checked before any reaches the browser: only keys of a web
// origin of the site itself are read; a key that names another site's origin in any spelling is
// refused.
func TestReviewMarksKeysHostileRefused(t *testing.T) {
	for _, k := range []string{
		"https://app.test@evil.test/",
		"https://evil.test/app.test/",
		"https://APP.test/",
		"https://app.test.evil.test/",
		"file:///app.test/",
		"chrome-extension://app.test/",
		"javascript://app.test/",
		"https://app.test\u0001/",
		"https://app.test/\x00^0https://evil.test",
		"https:/app.test/",
		"https://xn--pp-0ia.test/",
		"https://[::1]/",
	} {
		doc := fmt.Sprintf(`{"version":1,"sites":{"app.test":{"keys":[%q]}}}`, k)
		if _, err := parseMarks([]byte(doc)); err == nil {
			t.Errorf("accepted the key %q", k)
		}
	}
	ok := `{"version":1,"sites":{"app.test":{"keys":["https://www.app.test:8443/^0https://a.test","http://app.test/"]}}}`
	if _, err := parseMarks([]byte(ok)); err != nil {
		t.Errorf("refused keys of the site: %v", err)
	}
}

// A marks file that holds more storage keys for a site than a session ever records (maxKeys) is
// refused (each key is one browser call when the site is cleaned before a secret), and never
// more than maxKeys are loaded for a site.
func TestReviewMarksFileKeysBounded(t *testing.T) {
	var ks []string
	for i := 0; i < maxKeys*8; i++ {
		ks = append(ks, fmt.Sprintf("%q", fmt.Sprintf("https://app.test/^0https://t%d.test", i)))
	}
	doc := `{"version":1,"sites":{"app.test":{"keys":[` + strings.Join(ks, ",") + `]}}}`
	d, err := parseMarks([]byte(doc))
	if err != nil {
		return // refused: holds
	}
	var ts taintSet
	ts.load(d)
	if n := len(ts.keysOf([]string{"app.test"})); n > maxKeys {
		t.Errorf("a marks file of %d bytes loaded %d storage keys for one site (a session keeps at most %d)", len(doc), n, maxKeys)
	}
}
