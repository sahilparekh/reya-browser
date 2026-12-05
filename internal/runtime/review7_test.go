package runtime

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/page"
)

// review7: the service's output masker (whole values of the sources, then the starts and ends of
// the secrets typed in live sessions), and the storage keys kept in a profile's marks file.

// review7Masker returns a service whose masker knows value (named name) in the vault and as typed
// in session "s1", as it is once a secret has been typed.
func review7Masker(t *testing.T, name, value string) *Service {
	t.Helper()
	v := scratchVault(t)
	putVault(t, v, name, value, []string{"app.test"}, nil)
	s := &Service{frags: page.NewFragmentSet()}
	s.masker = fragMasker{inner: &vaultSource{v: v}, frags: s.frags}
	s.frags.Add("s1", name, value)
	return s
}

// startsAndEnds returns the starts and ends of v, at least min characters long, that s contains.
func startsAndEnds(s, v string, min int) []string {
	rs := []rune(v)
	var out []string
	for n := len(rs); n >= min; n-- {
		if p := string(rs[:n]); strings.Contains(s, p) {
			out = append(out, p)
		}
		if e := string(rs[len(rs)-n:]); strings.Contains(s, e) {
			out = append(out, e)
		}
	}
	return out
}

// Every spelling of the whole value the vault knows is hidden by the vault first, under its name;
// the starts and ends pass then leaves no start or end and does not cut the label. A spelling the
// vault does not know (JSON with "\/" for "/") is still covered, by a start and an end.
func TestReviewFragmentsAfterWholeValueForms(t *testing.T) {
	const v = "Qx7-Lm4/Rt9+Wz2!"
	s := review7Masker(t, "PW", v)
	forms := map[string]string{
		"raw":       v,
		"query":     url.QueryEscape(v),
		"path":      url.PathEscape(v),
		"lower-hex": "Qx7-Lm4%2fRt9%2bWz2%21",
		"base64":    base64.StdEncoding.EncodeToString([]byte(v)),
		"hex":       hex.EncodeToString([]byte(v)),
		"upper":     strings.ToUpper(v),
		"lower":     strings.ToLower(v),
	}
	for name, f := range forms {
		in := `{"a":"` + f + `","b":1}`
		out := s.Mask(in)
		if !strings.Contains(out, "[secret:PW]") {
			t.Errorf("%s: %q -> %q: no whole label", name, in, out)
		}
		if got := startsAndEnds(out, v, 4); len(got) > 0 {
			t.Errorf("%s: %q -> %q shows %q", name, in, out, got)
		}
	}
	in := `{"a":"` + strings.ReplaceAll(v, "/", `\/`) + `"}`
	if out := s.Mask(in); len(startsAndEnds(out, v, 4)) > 0 || strings.Contains(out, "Rt9+") {
		t.Errorf("json with escaped slash: %q -> %q", in, out)
	}
}

// What a page sends or shows while a secret is typed (a live check sent as it grows, an echo of
// the end): every raw start and end, four characters or longer, is hidden, Unicode included.
func TestReviewFragmentsRawStartsAndEnds(t *testing.T) {
	for _, v := range []string{"Ab9!z", "Kp5-Vb8!Qx", "pässwört-Ünï-9€"} {
		s := review7Masker(t, "PW", v)
		rs := []rune(v)
		for n := 4; n < len(rs); n++ {
			for _, piece := range []string{string(rs[:n]), string(rs[len(rs)-n:])} {
				in := "q=" + piece + "&x=1"
				out := s.Mask(in)
				if got := startsAndEnds(out, v, 4); len(got) > 0 {
					t.Errorf("%q: %q -> %q shows %q", v, in, out, got)
				}
				if !utf8.ValidString(out) {
					t.Errorf("%q: %q -> invalid UTF-8 %q", v, in, out)
				}
			}
		}
	}
}

// Masking while values are added and dropped from other goroutines (run with -race): a value
// whose session stays open is always hidden.
func TestReviewFragmentsConcurrent(t *testing.T) {
	const kept = "Kept-Value-1234"
	s := review7Masker(t, "PW", kept)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				owner := fmt.Sprintf("o%d", g)
				s.frags.Add(owner, "", fmt.Sprintf("Other-%d-%d-Value", g, i))
				if i%3 == 0 {
					s.frags.Drop(owner)
				}
			}
		}(g)
	}
	for i := 0; i < 400; i++ {
		if out := s.Mask("typed " + kept[:9] + " / " + kept[6:]); strings.Contains(out, kept[:9]) || strings.Contains(out, kept[6:]) {
			t.Fatalf("shown while values change: %q", out)
		}
	}
	wg.Wait()
}

// A start of a typed secret that reaches an output in an escaped spelling: JSON (a request body
// sent as the user types, a quote or backslash in the value), a \u escape of a non-ASCII
// character (servers that escape everything outside ASCII), or an HTML entity (an echo in a page's
// source, seen in the network detail). A start one character short of the value is hidden in
// those spellings, as the whole value is.
func TestReviewFragmentEscapedStartsHidden(t *testing.T) {
	cases := []struct {
		name, value, text, shown string
	}{
		{"json quote", `P"ssw0rd-Value-77`, `{"pw":"P\"ssw0rd-Value-7"}`, `ssw0rd-Value-7`},
		{"json backslash", `C:\Users-Secret-91`, `{"pw":"C:\\Users-Secret-9"}`, `Users-Secret-9`},
		{"unicode escape", `päss-Wört-Value-5`, `{"pw":"p\u00e4ss-W\u00f6rt-Value-"}`, `rt-Value-`},
		{"html entity", `Tom&Jerry-Secret-42`, `<p>typed: Tom&amp;Jerry-Secret-4</p>`, `Jerry-Secret-4`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := review7Masker(t, "PW", c.value)
			if out := s.Mask(c.text); strings.Contains(out, c.shown) {
				t.Errorf("%q -> %q: %d of the secret's %d characters are shown", c.text, out,
					utf8.RuneCountInString(c.shown), utf8.RuneCountInString(c.value))
			}
		})
	}
}

// A start of a typed secret in another letter case (a page that upper-cases what is typed, a
// server that lower-cases it) or with lower-case percent escapes: hidden, as the whole value is.
func TestReviewFragmentCaseChangedStartsHidden(t *testing.T) {
	const v = "Hunter2/Secret+Value"
	s := review7Masker(t, "PW", v)
	for _, in := range []string{
		"echo: " + strings.ToUpper(v[:17]),
		"echo: " + strings.ToLower(v[:17]),
		"q=" + strings.ToLower(url.QueryEscape(v[:17])),
	} {
		if out := s.Mask(in); out == in {
			t.Errorf("%q is shown as it is (a start of %d of the secret's %d characters)", in, 17, len(v))
		}
	}
}

// A start of a typed secret in base64 or hex (a page that encodes what is typed so far before it
// sends it): hidden, as the whole value is.
func TestReviewFragmentEncodedStartsHidden(t *testing.T) {
	const v = "Qx7-Lm4-Rt9-Wz2-Kp5!"
	s := review7Masker(t, "PW", v)
	prefix := v[:15]
	for name, in := range map[string]string{
		"base64": "token=" + base64.StdEncoding.EncodeToString([]byte(prefix)),
		"hex":    "token=" + hex.EncodeToString([]byte(prefix)),
	} {
		if out := s.Mask(in); out == in {
			t.Errorf("%s: %q is shown as it is (it decodes to %q)", name, in, prefix)
		}
	}
}

// The starts and ends pass leaves the labels the vault has just written alone: a typed secret
// that begins like the label's text ("secret…") or like another secret's name does not cut a
// label up, so the agent still sees which secret stood there.
func TestReviewFragmentKeepsWholeValueLabel(t *testing.T) {
	t.Run("label text", func(t *testing.T) {
		s := review7Masker(t, "PW", "secret-Sauce-42")
		if out := s.Mask("x secret-Sauce-42 y"); out != "x [secret:PW] y" {
			t.Errorf("got %q; want %q", out, "x [secret:PW] y")
		}
	})
	t.Run("another secret's name", func(t *testing.T) {
		v := scratchVault(t)
		putVault(t, v, "TOKEN", "Vault-Token-Value-1", []string{"app.test"}, nil)
		putVault(t, v, "PW", "TOKEN-9931-xyz", []string{"app.test"}, nil)
		s := &Service{frags: page.NewFragmentSet()}
		s.masker = fragMasker{inner: &vaultSource{v: v}, frags: s.frags}
		s.frags.Add("s1", "PW", "TOKEN-9931-xyz")
		if out := s.Mask("a=Vault-Token-Value-1"); out != "a=[secret:TOKEN]" {
			t.Errorf("got %q; want %q", out, "a=[secret:TOKEN]")
		}
	})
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
