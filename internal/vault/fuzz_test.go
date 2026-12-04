package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// seedVaultFile builds a real vault.json with a few records and returns its bytes.
func seedVaultFile(tb testing.TB) []byte {
	tb.Helper()
	data := tb.TempDir()
	dir := filepath.Join(data, "vault")
	v, err := Open(dir, Options{Sources: []KeySource{NewStaticKeySource("env", newKey())}, Create: true, Logger: discardLogger()})
	if err != nil {
		tb.Fatal(err)
	}
	for _, c := range canaries {
		if _, err := v.Put(PutRequest{Name: c.name, Kind: c.kind, Value: []byte(c.value), Scope: ScopeUpdate{Domains: StringList(c.domains...)}}); err != nil {
			tb.Fatal(err)
		}
	}
	v.Put(PutRequest{Name: "APP_USER", Value: []byte("rotated.user@app.test")})
	v.Close()
	b, err := os.ReadFile(filepath.Join(dir, fileVault))
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// FuzzParseVaultFile feeds arbitrary bytes to the vault file parser, the record
// decoder and the open path with an unrelated key. Nothing may panic, and nothing
// may decrypt without the vault's key.
func FuzzParseVaultFile(f *testing.F) {
	seed := seedVaultFile(f)
	f.Add(seed)
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"format":"reya-vault/1","vault_id":"v_000000000000","key_id":"kid_0000000000000000","cipher":"xchacha20poly1305","created_at":"2026-01-01T00:00:00Z","audit_key":{"nonce":"","ct":""},"records":[],"retired":[]}`))
	f.Add(bytes.Replace(seed, []byte(`"app.test"`), []byte(`"*.com"`), 1))
	f.Add([]byte(strings.Repeat("[", 1000)))
	f.Fuzz(func(t *testing.T, data []byte) {
		vf, err := parseVaultFile(data)
		if err != nil {
			return
		}
		for i := range vf.Records {
			decodeRecord(&vf.Records[i])
		}
		dir := filepath.Join(t.TempDir(), "vault")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fileVault), data, 0o600); err != nil {
			t.Fatal(err)
		}
		// A random key never matches the header's key id.
		v, err := Open(dir, Options{Sources: []KeySource{NewStaticKeySource("env", newKey())}, Logger: discardLogger()})
		if err == nil {
			v.Close()
			t.Fatal("opened a vault with an unrelated key")
		}
	})
}

// FuzzMasker checks masker invariants on arbitrary text and chunking: streaming in
// any chunks equals one-shot masking, no complete value survives one-shot masking,
// and MaskTail never panics.
func FuzzMasker(f *testing.F) {
	entries := []MaskEntry{
		{Name: "PW", Value: []byte(`Cn7!&<"'é-pw-9f3a`)},
		{Name: "KEY", Value: []byte("sk-canary-0123456789abcdefABCD")},
		{Name: "PIN", Value: []byte("4821")},
		{Name: "AB", Value: []byte("abababab")},
		{Name: "SIX", Value: []byte("q1w2e3")},
	}
	tbl := NewMaskTable(entries)
	pats, names, short := compileForms(entries)
	f.Add([]byte("x 4821 sk-canary-0123456789abcdefABCD y"), uint8(3))
	f.Add([]byte(`{"p":"Cn7!&<\"'é-pw-9f3a"}`), uint8(1))
	f.Add([]byte("abababababababab 14821 q1w2e3Q1W2E3"), uint8(7))
	f.Add([]byte("c2stY2FuYXJ5LTAxMjM0NTY3ODlhYmNkZWZBQkNE"), uint8(2))
	f.Add([]byte(""), uint8(0))
	f.Fuzz(func(t *testing.T, text []byte, chunk uint8) {
		want := tbl.MaskBytes(bytes.Clone(text))
		for _, e := range entries {
			if len(e.Value) >= minSubstringRunes && bytes.Contains(want, e.Value) {
				t.Fatalf("value %s survived masking", e.Name)
			}
		}
		step := int(chunk%16) + 1
		var out bytes.Buffer
		s := tbl.NewStream(&out)
		for i := 0; i < len(text); {
			n := min(step, len(text)-i)
			s.Write(text[i : i+n])
			i += n
			step = step%7 + 1
		}
		s.Close()
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("stream (%d bytes) differs from one-shot (%d bytes)", out.Len(), len(want))
		}
		if ref := referenceMask(pats, names, short, text); !bytes.Equal(ref, want) {
			t.Fatalf("automaton (%d bytes) differs from the reference matcher (%d bytes)", len(want), len(ref))
		}
		tbl.MaskTail(text)
		tbl.MaskString(string(text))
	})
}

// referenceMask is a naive matcher used as an oracle. It finds every acceptable
// occurrence of every pattern by brute force (a pattern of fewer than six characters
// counts only between non-letters/non-digits), sorts them by start (longest first
// on ties) and masks the union: a run of overlapping occurrences becomes one region,
// labelled with the name of each occurrence that extends the region, without
// repeating the previous name.
func referenceMask(pats [][]byte, names []string, short []bool, text []byte) []byte {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	type occ struct{ start, end, p int }
	var occs []occ
	for p, pat := range pats {
		if len(pat) == 0 {
			continue
		}
		for i := 0; i+len(pat) <= len(text); i++ {
			if !bytes.Equal(text[i:i+len(pat)], pat) {
				continue
			}
			end := i + len(pat)
			if short[p] {
				before, _ := utf8.DecodeLastRune(text[:i])
				after, _ := utf8.DecodeRune(text[end:])
				if word(before) || word(after) {
					continue
				}
			}
			occs = append(occs, occ{i, end, p})
		}
	}
	if len(occs) == 0 {
		return text
	}
	sort.Slice(occs, func(i, j int) bool {
		if occs[i].start != occs[j].start {
			return occs[i].start < occs[j].start
		}
		return occs[i].end > occs[j].end
	})
	var out []byte
	pos, regEnd, last := 0, -1, ""
	for _, o := range occs {
		if o.start < regEnd {
			if o.end > regEnd {
				if names[o.p] != last {
					out = append(out, Marker(names[o.p])...)
					last = names[o.p]
				}
				regEnd, pos = o.end, o.end
			}
			continue
		}
		out = append(out, text[pos:o.start]...)
		out = append(out, Marker(names[o.p])...)
		last, regEnd, pos = names[o.p], o.end, o.end
	}
	return append(out, text[pos:]...)
}

// FuzzParsePattern: no panic; a parsed pattern re-parses to the same canonical form.
func FuzzParsePattern(f *testing.F) {
	for _, s := range []string{"app.test", "*.app.test", ".app.test", "http://app.test:8080", "[::1]:1", "Bücher.example", "*", "*.com"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, err := ParsePattern(s)
		if err != nil {
			return
		}
		q, err := ParsePattern(p.String())
		if err != nil || q.String() != p.String() {
			t.Fatalf("canonical form does not round-trip")
		}
	})
}

// FuzzParsePlaceholders: no panic; text without any tag-like sequence is one literal.
func FuzzParsePlaceholders(f *testing.F) {
	for _, s := range []string{"<secret>A_B</secret>", "<SECRET >X</secret>", "a<totp>T1</totp>b", "<secret>X.username</secret>", "plain"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		parts, err := ParsePlaceholders(s)
		if err != nil {
			return
		}
		var lit strings.Builder
		for _, p := range parts {
			if p.Kind == PartLiteral {
				if HasPlaceholder(p.Text) {
					t.Fatal("literal part holds a tag")
				}
				lit.WriteString(p.Text)
			} else if !ValidName(p.Name) {
				t.Fatal("invalid name accepted")
			}
		}
		if !HasPlaceholder(s) && lit.String() != s {
			t.Fatal("plain text changed")
		}
	})
}
