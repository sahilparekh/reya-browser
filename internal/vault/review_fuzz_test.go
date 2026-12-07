package vault

// Independent review fuzz targets. All values are fake; failures report sizes and
// names only.

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// FuzzReviewMaskSecrets fuzzes the secret values themselves as well as the text:
// one-shot masking agrees with the naive reference matcher, a stream split at any
// point equals one-shot masking, and no value of 6+ characters survives outside the
// markers.
func FuzzReviewMaskSecrets(f *testing.F) {
	f.Add([]byte("x abcdefgh12345678 y"), []byte("abcdefgh12"), []byte("gh12345678"), uint16(5))
	f.Add([]byte("pin 4821, 14821"), []byte("4821"), []byte("Cn7!&<\"'é-pw-9f3a"), uint16(9))
	f.Add([]byte("aaaaaaaaaaaaaaaaaaaab"), []byte("aaaaaa"), []byte("aaaaaaaaab"), uint16(3))
	f.Add([]byte("c2stY2FuYXJ5LTAxMjM0NTY3ODlhYmNkZWZBQkNE"), []byte("sk-canary-0123456789abcdefABCD"), []byte("пароль"), uint16(20))
	f.Fuzz(func(t *testing.T, text, v1, v2 []byte, split uint16) {
		vals := [][]byte{v1, v2}
		for _, v := range vals {
			// The vault refuses NUL in values; NUL blanks markers below.
			if len(v) > 256 || !utf8.Valid(v) || bytes.ContainsAny(v, "[]\x00") {
				return
			}
		}
		if len(text) > 4096 {
			return
		}
		entries := []MaskEntry{{Name: "V1", Value: bytes.Clone(v1)}, {Name: "V2", Value: bytes.Clone(v2)}}
		tbl := NewMaskTable(entries)
		pats, names, short, _, _ := compileForms(entries)
		want := tbl.MaskBytes(bytes.Clone(text))
		if ref := referenceMask(pats, names, short, text); !bytes.Equal(ref, want) {
			t.Fatalf("automaton (%d bytes) differs from the reference (%d bytes)", len(want), len(ref))
		}
		blanked := bytes.ReplaceAll(bytes.ReplaceAll(want, []byte(Marker("V1")), []byte{0}), []byte(Marker("V2")), []byte{0})
		for i, v := range vals {
			if utf8.RuneCount(v) >= minSubstringRunes && bytes.Contains(blanked, v) {
				t.Fatalf("value %d (%d bytes) survived masking", i+1, len(v))
			}
		}
		at := int(split) % (len(text) + 1)
		var out bytes.Buffer
		s := tbl.NewStream(&out)
		s.Write(text[:at])
		s.Write(text[at:])
		s.Close()
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("stream split at %d differs from one-shot", at)
		}
		if got := tbl.MaskJSON(string(text)); got != string(want) {
			t.Fatal("MaskJSON on a string differs from MaskBytes")
		}
	})
}

// FuzzReviewOriginScope: an origin string accepted by a pattern names the host the
// pattern allows, by an independent parse (net/url + IDNA lookup), and http is only
// matched with an opt-in or on loopback.
func FuzzReviewOriginScope(f *testing.F) {
	for _, s := range []string{"https://app.test", "https://app.test@evil.test", "https://evil.test#@app.test",
		"https://sub.app.test:8443/x", "http://app.test", "https://APP.test.", "https://ａｐｐ.test", "https://[::1]:1",
		"https://xn--pp-6kc.test", "https://app.test%00.evil.test"} {
		f.Add(s)
	}
	pats := map[string]Pattern{}
	for _, p := range []string{"app.test", "*.app.test", ".app.test", "app.test:8443", "http://legacy.test"} {
		pats[p] = MustParsePattern(p)
	}
	f.Fuzz(func(t *testing.T, s string) {
		o, err := ParseOrigin(s)
		if err != nil {
			return
		}
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil {
			t.Fatalf("ParseOrigin accepted what net/url rejects")
		}
		host := u.Hostname()
		if a, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, ".")); err == nil {
			host = strings.ToLower(a)
		}
		// Compare the serialized form (see TestReviewNumericHost for numeric hosts).
		if o2, err := ParseOrigin(o.String()); err != nil || o2.String() != o.String() {
			t.Fatalf("origin does not round-trip")
		}
		for name, p := range pats {
			if p.Match(o) != Matched {
				continue
			}
			ok := false
			switch name {
			case "app.test":
				ok = host == "app.test"
			case "app.test:8443":
				ok = host == "app.test" && o.Port == 8443
			case "*.app.test":
				ok = strings.HasSuffix(host, ".app.test") && host != "app.test"
			case ".app.test":
				ok = host == "app.test" || strings.HasSuffix(host, ".app.test")
			case "http://legacy.test":
				ok = host == "legacy.test"
			}
			if !ok || (o.Scheme == "http" && name != "http://legacy.test" && !o.Loopback()) {
				t.Fatalf("pattern %s matched an origin whose host does not fit (%d bytes in)", name, len(s))
			}
		}
	})
}

// FuzzReviewRecordAAD: two different canonical scopes never produce the same AAD.
func FuzzReviewRecordAAD(f *testing.F) {
	f.Add("A_B", "password", "app.test", "s1", "x", "A_B", "password", "app.test", "s1", "x", uint64(1), uint64(1))
	f.Add("AB", "note", "a.test,b.test", "", "", "AB", "note", "a.test", "b.test", "", uint64(1), uint64(2))
	f.Add("AB", "api_key", "", `s","s2`, "", "AB", "api_key", "", "s,s2", "", uint64(3), uint64(3))
	f.Fuzz(func(t *testing.T, n1, k1, d1, s1, a1, n2, k2, d2, s2, a2 string, ver1, ver2 uint64) {
		build := func(n, k, d, s, a string, ver uint64) (*meta, bool) {
			split := func(x string) []string {
				if x == "" {
					return nil
				}
				return strings.Split(x, ",")
			}
			// Invalid UTF-8 collapses to U+FFFD in JSON (TestReviewInvalidUTF8Globs).
			if !ValidName(n) || !Kind(k).Valid() || !utf8.ValidString(s) || !utf8.ValidString(a) {
				return nil, false
			}
			ds, err := ParsePatterns(split(d))
			if err != nil {
				return nil, false
			}
			ss, err := validateGlobs(split(s), "session")
			if err != nil {
				return nil, false
			}
			as, err := validateGlobs(split(a), "agent")
			if err != nil {
				return nil, false
			}
			return &meta{name: n, kind: Kind(k), domains: ds, sessions: ss, agents: as, version: ver}, true
		}
		m1, ok1 := build(n1, k1, d1, s1, a1, ver1)
		m2, ok2 := build(n2, k2, d2, s2, a2, ver2)
		if !ok1 || !ok2 {
			return
		}
		same := m1.name == m2.name && m1.kind == m2.kind && m1.version == m2.version &&
			slicesEqual(patternStrings(m1.domains), patternStrings(m2.domains)) &&
			slicesEqual(m1.sessions, m2.sessions) && slicesEqual(m1.agents, m2.agents)
		if eq := bytes.Equal(recordAAD("v_0123456789ab", m1), recordAAD("v_0123456789ab", m2)); eq != same {
			t.Fatalf("AAD equality %v but scope equality %v", eq, same)
		}
	})
}

// FuzzReviewTamperedFile opens arbitrary edits of a real vault file with the right
// key. Whatever the edit, a record that comes out readable carries exactly the
// metadata it was sealed with, resolves to its own value only, and is refused on
// evil.test unless that was its own scope; nothing panics.
func FuzzReviewTamperedFile(f *testing.F) {
	key := newKey()
	type orig struct {
		meta  string
		value string
	}
	original := map[string]orig{}
	data := f.TempDir()
	v, err := Open(filepath.Join(data, "vault"), Options{Sources: []KeySource{NewStaticKeySource("env", key)}, Create: true, Logger: discardLogger()})
	if err != nil {
		f.Fatal(err)
	}
	for _, c := range []struct {
		name, val string
		doms      []string
	}{{"SECRET_A", "alpha-value-111", []string{"app.test"}}, {"SECRET_B", "bravo-value-222", []string{"evil.test", "other.test"}},
		{"SECRET_C", "charlie-value-333", []string{".app.test"}}, {"SECRET_A", "alpha-value-112", nil}} {
		req := PutRequest{Name: c.name, Kind: KindPassword, Value: []byte(c.val), Actor: ActorCLI}
		if c.doms != nil {
			req.Scope.Domains = StringList(c.doms...)
		}
		if _, err := v.Put(req); err != nil {
			f.Fatal(err)
		}
		original[c.name] = orig{value: c.val}
	}
	metaKey := func(m Meta) string {
		return string(m.Kind) + "|" + strings.Join(m.Domains, ",") + "|" + strings.Join(m.EmbedOrigins, ",") + "|" +
			strings.Join(m.Sessions, ",") + "|" + strings.Join(m.Agents, ",") + "|" + string(rune('0'+m.Version))
	}
	list, _ := v.List(0, 0)
	for _, m := range list {
		o := original[m.Name]
		o.meta = metaKey(m)
		original[m.Name] = o
	}
	v.Close()
	seed, err := os.ReadFile(filepath.Join(data, "vault", fileVault))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add(bytes.Replace(seed, []byte(`"app.test"`), []byte(`"evil.test"`), 1))
	f.Add(bytes.Replace(seed, []byte(`"SECRET_A"`), []byte(`"SECRET_B"`), 1))
	f.Add(bytes.Replace(seed, []byte(`"version": 2`), []byte(`"version": 1`), 1))
	f.Fuzz(func(t *testing.T, file []byte) {
		if _, err := parseVaultFile(file); err != nil {
			return
		}
		dir := filepath.Join(t.TempDir(), "vault")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, fileVault), file, 0o600)
		v, err := Open(dir, Options{Sources: []KeySource{NewStaticKeySource("env", key)}, Logger: discardLogger()})
		if err != nil {
			return
		}
		defer v.Close()
		list, _ := v.List(0, 0)
		for _, m := range list {
			if !m.Readable {
				continue
			}
			o, ok := original[m.Name]
			if !ok || metaKey(m) != o.meta {
				t.Fatalf("a readable record %s carries metadata it was not sealed with", m.Name)
			}
			for _, origin := range []string{"https://app.test", "https://evil.test", "https://x.app.test"} {
				p, err := v.Resolve(m.Name, Use{Origins: []string{origin}})
				if err != nil {
					continue
				}
				good := p.Equal([]byte(o.value))
				p.Wipe()
				if !good {
					t.Fatalf("%s resolved to another value", m.Name)
				}
				if origin == "https://evil.test" && m.Name != "SECRET_B" {
					t.Fatalf("%s released on evil.test", m.Name)
				}
			}
		}
	})
}
