package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"
)

// canaryTable builds a masker from the fixture canaries through a real vault, so the
// per-kind expansion (basic auth parts, TOTP seed) is the one the vault uses.
func canaryMasker(t testing.TB) (Masker, func()) {
	t.Helper()
	data := t.TempDir()
	v, err := Open(data+"/vault", Options{Sources: []KeySource{NewStaticKeySource("env", newKey())}, Create: true, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range canaries {
		req := PutRequest{Name: c.name, Kind: c.kind, Value: []byte(c.value), Scope: ScopeUpdate{Domains: StringList(c.domains...)}}
		if _, err := v.Put(req); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []struct{ name, val string }{{"PIN4", "4821"}, {"PIN3", "482"}} {
		if _, err := v.Put(PutRequest{Name: p.name, Kind: KindNote, Value: []byte(p.val)}); err != nil {
			t.Fatal(err)
		}
	}
	return v.Masker(), func() { v.Close() }
}

// noise returns deterministic filler text that mixes words, punctuation and JSON.
func noise(r *rand.Rand, n int) string {
	words := []string{"the", "login", "form", "{", "}", "\"k\":", "value", "=", "&", "<div>", "</div>", "\n", "x9", "token", "%20", "...", "é"}
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(words[r.IntN(len(words))])
		b.WriteByte(" ,;:"[r.IntN(4)])
	}
	return b.String()
}

// Test06MASK01: every canary, in every masked form, embedded in
// random text, is replaced with [secret:NAME].
func Test06MASK01(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()
	r := rand.New(rand.NewPCG(1, 2))
	checked := 0
	for _, c := range canaries {
		for _, e := range maskEntries(c.name, c.kind, []byte(c.value)) {
			forms, standalone := valueForms(e.Value)
			if standalone || len(forms) == 0 {
				t.Fatalf("%s: canary unexpectedly short", c.name)
			}
			for fi, f := range forms {
				for trial := 0; trial < 3; trial++ {
					text := noise(r, r.IntN(40)) + " " + string(f) + " " + noise(r, r.IntN(40))
					out := m.MaskString(text)
					if strings.Contains(out, string(f)) {
						t.Fatalf("%s form #%d (%s) survived masking", c.name, fi, fp(f))
					}
					if !strings.Contains(out, Marker(c.name)) {
						t.Fatalf("%s form #%d (%s): no marker in output", c.name, fi, fp(f))
					}
					checked++
				}
			}
		}
	}
	t.Logf("checked %d form placements", checked)

	// Specific real-world encodings, spelled out.
	pw := canary("APP_PASSWORD")
	var jsonNoHTML bytes.Buffer
	enc := json.NewEncoder(&jsonNoHTML)
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]string{"pw": pw})
	jsonHTML, _ := json.Marshal(map[string]string{"pw": pw})
	for label, text := range map[string]string{
		"json":          string(jsonHTML),
		"json-no-html":  jsonNoHTML.String(),
		"query":         "https://app.test/?p=" + url.QueryEscape(pw),
		"html":          "<p>" + htmlEsc(pw) + "</p>",
		"go-quote":      fmt.Sprintf("%q", pw),
		"hex":           fmt.Sprintf("%x", pw),
		"base64":        base64.StdEncoding.EncodeToString([]byte(pw)),
		"upper":         strings.ToUpper(canary("APP_API_KEY")),
		"json-ascii":    `{"pw":"Cn7!\u0026\u003c\"'\u00e9-pw-9f3a"}`, // Go json.Marshal, then non-ASCII escaped
		"python-escape": `{"pw": "Cn7!&<\"'\u00e9-pw-9f3a"}`,          // Python json.dumps (ensure_ascii)
	} {
		out := m.MaskString(text)
		if out == text || !strings.Contains(out, "[secret:APP_") {
			t.Errorf("%s: not masked", label)
		}
	}
}

func htmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", `"`, "&quot;", "'", "&#x27;").Replace(s)
}

// Test06MASK02: base64 of "user:pass" (a Basic auth header) and of a
// JSON blob containing the password, at every alignment, are masked.
func Test06MASK02(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()

	hdr := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("basicuser01:Basic-Canary-77"))
	if out := m.MaskString(hdr); !strings.Contains(out, Marker("APP_BASIC")) || strings.Contains(out, hdr[21:]) {
		t.Fatal("Basic auth header not masked")
	}

	pw := canary("APP_PASSWORD")
	encs := map[string]*base64.Encoding{"std": base64.StdEncoding, "url": base64.URLEncoding, "raw": base64.RawStdEncoding}
	for pad := 0; pad < 6; pad++ {
		for _, html := range []bool{true, false} {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(html)
			enc.Encode(map[string]any{"p": strings.Repeat("x", pad), "password": pw, "n": 1})
			for name, b64 := range encs {
				blob := b64.EncodeToString(buf.Bytes())
				out := m.MaskString("data=" + blob + "&next=1")
				if !strings.Contains(out, Marker("APP_PASSWORD")) {
					t.Errorf("base64 JSON blob (pad %d, html %v, %s) not masked", pad, html, name)
				}
			}
		}
	}
	// A secret in the middle of a long base64 stream of random bytes, every offset.
	r := rand.New(rand.NewPCG(3, 4))
	key := canary("APP_API_KEY")
	for pre := 0; pre < 9; pre++ {
		data := make([]byte, 0, 64)
		for i := 0; i < pre+10; i++ {
			data = append(data, byte(r.IntN(256)))
		}
		data = append(data, key...)
		for i := 0; i < 7; i++ {
			data = append(data, byte(r.IntN(256)))
		}
		out := m.MaskString(base64.StdEncoding.EncodeToString(data))
		if !strings.Contains(out, Marker("APP_API_KEY")) {
			t.Errorf("value at byte offset %d of a base64 stream not masked", pre+10)
		}
	}
}

// Test06MASK05: a canary split across 2..N writes of a stream is
// masked, and the stream output equals one-shot masking; a body cut at a size cap
// inside a value is tail-masked.
func Test06MASK05(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()
	text := []byte("start " + canary("APP_PASSWORD") + " mid 4821 " + canary("APP_API_KEY") + " " +
		base64.StdEncoding.EncodeToString([]byte("basicuser01:Basic-Canary-77")) + " end 4821")
	want := m.MaskBytes(bytes.Clone(text))
	if bytes.Contains(want, []byte(canary("APP_API_KEY"))) {
		t.Fatal("one-shot masking failed")
	}
	// Every single split point.
	for i := 0; i <= len(text); i++ {
		var out bytes.Buffer
		s := m.NewStream(&out)
		s.Write(text[:i])
		s.Write(text[i:])
		s.Close()
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("split at %d: stream output differs from one-shot (%d vs %d bytes)", i, out.Len(), len(want))
		}
	}
	// Random chunkings into up to N pieces, including 1-byte writes.
	r := rand.New(rand.NewPCG(5, 6))
	for trial := 0; trial < 300; trial++ {
		var out bytes.Buffer
		s := m.NewStream(&out)
		for rest := text; len(rest) > 0; {
			n := 1 + r.IntN(min(len(rest), 1+r.IntN(12)))
			s.Write(rest[:n])
			rest = rest[n:]
		}
		s.Close()
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("trial %d: stream output differs from one-shot", trial)
		}
	}

	// Size cap: the body is cut inside the API key.
	key := canary("APP_API_KEY")
	for cut := minTailLen; cut < len(key); cut++ {
		body := []byte("prefix " + canary("APP_PASSWORD") + " then " + key[:cut])
		out := m.MaskTail(body)
		if !bytes.HasSuffix(out, []byte("[secret:APP_API_KEY…]")) || bytes.Contains(out, []byte(key[:cut])) {
			t.Fatalf("cut %d: tail not masked", cut)
		}
		if !bytes.Contains(out, []byte(Marker("APP_PASSWORD"))) {
			t.Fatalf("cut %d: full value before the tail not masked", cut)
		}
	}
	// A short trailing prefix is left alone (too ambiguous to mask).
	if out := m.MaskTail([]byte("ends with sk-c")); string(out) != "ends with sk-c" {
		t.Fatal("5-byte tail was masked")
	}
}

// Test06MASK07: a 4-character secret is masked only as a standalone
// token, a 3-character one never.
func Test06MASK07(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()
	cases := map[string]string{
		"4821 / 14821 / 482 / 2019": "[secret:PIN4] / 14821 / 482 / 2019",
		"pin:4821.":                 "pin:[secret:PIN4].",
		"48211 a4821 4821b _4821_":  "48211 a4821 4821b _[secret:PIN4]_",
		"4821":                      "[secret:PIN4]",
		"x4821 4821":                "x4821 [secret:PIN4]",
		"482 482 482":               "482 482 482",
		`{"pin":"4821"}`:            `{"pin":"[secret:PIN4]"}`,
	}
	for in, want := range cases {
		if got := m.MaskString(in); got != want {
			t.Errorf("MaskString(%q) = %q, want %q", in, got, want)
		}
	}
	// Streamed, the right boundary is decided by the next write.
	for _, parts := range [][]string{{"a 48", "21b"}, {"a 4821", " b"}, {"a 4821", ""}, {"x", "4821 "}} {
		var out bytes.Buffer
		s := m.NewStream(&out)
		for _, p := range parts {
			s.Write([]byte(p))
		}
		s.Close()
		want := m.MaskString(strings.Join(parts, ""))
		if out.String() != want {
			t.Errorf("stream %q = %q, want %q", parts, out.String(), want)
		}
	}
}

func TestMaskerOrderingAndOverlap(t *testing.T) {
	tbl := NewMaskTable([]MaskEntry{
		{Name: "SHORT", Value: []byte("abcdef12")},
		{Name: "LONG", Value: []byte("abcdef12345678")},
		{Name: "INNER", Value: []byte("cdef1234")},
		{Name: "OTHER", Value: []byte("zzzzyyyy")},
	})
	cases := map[string]string{
		"..abcdef12345678..":     "..[secret:LONG]..", // longest at the same start
		"..abcdef12..":           "..[secret:SHORT]..",
		"..xcdef1234..":          "..x[secret:INNER]..",
		"abcdef1234zzzzyyyy":     "[secret:SHORT][secret:INNER][secret:OTHER]", // overlapping values: their union is masked
		"xxabcdef12345678zz":     "xx[secret:LONG]zz",                          // values inside another add no marker
		"zzzzyyyyzzzzyyyy":       "[secret:OTHER][secret:OTHER]",
		"":                       "",
		"no secrets here at all": "no secrets here at all",
	}
	for in, want := range cases {
		if got := tbl.MaskString(in); got != want {
			t.Errorf("MaskString(%q) = %q, want %q", in, got, want)
		}
	}
	out, hits := tbl.Mask([]byte("a abcdef12345678 b zzzzyyyy"))
	if string(out) != "a [secret:LONG] b [secret:OTHER]" || len(hits) != 2 ||
		hits[0] != (Hit{Name: "LONG", Start: 2, End: 16}) || hits[1] != (Hit{Name: "OTHER", Start: 19, End: 27}) {
		t.Errorf("Mask = %q %+v", out, hits)
	}
	// Formatting the table or entries never shows values.
	e := MaskEntry{Name: "X", Value: []byte("visible-value-123")}
	for _, s := range []string{fmt.Sprint(e), fmt.Sprintf("%+v %#v %s %q %x", e, e, e, e, e), fmt.Sprintf("%v %+v %#v", tbl, tbl, tbl)} {
		if strings.Contains(s, "visible-value-123") || strings.Contains(s, "abcdef") || strings.Contains(s, "616263") {
			t.Errorf("formatting leaks: %d bytes", len(s))
		}
	}
	if b, _ := json.Marshal(e); bytes.Contains(b, []byte("visible")) {
		t.Error("MaskEntry JSON leaks the value")
	}
}

func TestMaskJSON(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()
	key := canary("APP_API_KEY")
	in := map[string]any{
		"a": []any{"x " + key, 1.5, true, nil, map[string]any{key: "v"}},
		"b": json.RawMessage(`{"k":"` + key + `"}`),
		"c": []string{key},
		"d": struct{ K string }{K: key},
		"e": map[string]string{"k": key},
		"f": []byte(key),
	}
	out := m.MaskJSON(in)
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(key)) {
		t.Fatal("MaskJSON left the value")
	}
	if bytes.Count(b, []byte("[secret:APP_API_KEY]")) < 6 {
		t.Fatalf("MaskJSON: %d markers", bytes.Count(b, []byte("[secret:APP_API_KEY]")))
	}
	// The input is not modified.
	if in["a"].([]any)[0] != "x "+key {
		t.Fatal("MaskJSON modified its input")
	}
}

func TestRetiredValuesStayMasked(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	clock := now
	v := e.open(func(o *Options) { o.Now = func() time.Time { return clock } })
	defer v.Close()
	m := v.Masker()
	mustPut(t, v, "APP_API_KEY", KindAPIKey, "sk-old-value-000111", "app.test")
	mustPut(t, v, "APP_API_KEY", "", "sk-new-value-222333")
	got := m.MaskString("sk-old-value-000111 sk-new-value-222333")
	if got != "[secret:APP_API_KEY] [secret:APP_API_KEY]" {
		t.Fatal("old or new value not masked after rotation")
	}
	// The old value cannot be resolved; only the new one is.
	p, err := v.Resolve("APP_API_KEY", Use{Origins: []string{"https://app.test"}})
	if err != nil || !p.Equal([]byte("sk-new-value-222333")) {
		t.Fatal("resolve after rotation")
	}
	p.Wipe()
	if err := v.Delete("APP_API_KEY", ActorCLI); err != nil {
		t.Fatal(err)
	}
	if m.MaskString("sk-new-value-222333") != Marker("APP_API_KEY") {
		t.Fatal("deleted value not masked")
	}
	clock = now.Add(RetiredTTL + time.Minute)
	v.lastCheck.Store(0)
	if m.MaskString("sk-old-value-000111") != "sk-old-value-000111" {
		t.Fatal("retired value still masked after its TTL")
	}
}

// Benchmark06PERF01: MaskBytes over 10 MB of text with 100 secrets
// (target: at least 200 MB/s on one core).
func Benchmark06PERF01(b *testing.B) {
	r := rand.New(rand.NewPCG(7, 8))
	const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_!@#"
	entries := make([]MaskEntry, 100)
	for i := range entries {
		v := make([]byte, 10+r.IntN(30))
		for j := range v {
			v[j] = alnum[r.IntN(len(alnum))]
		}
		entries[i] = MaskEntry{Name: fmt.Sprintf("SECRET_%03d", i), Value: v}
	}
	tbl := NewMaskTable(entries)
	text := []byte(noise(r, 10<<20))
	// A realistic sprinkling of real hits.
	for i := 0; i < 200; i++ {
		e := entries[r.IntN(len(entries))]
		at := r.IntN(len(text) - len(e.Value))
		copy(text[at:], e.Value)
	}
	b.Logf("%d patterns", tbl.Len())
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for b.Loop() {
		out := tbl.MaskBytes(text)
		if len(out) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkMaskBuild100(b *testing.B) {
	r := rand.New(rand.NewPCG(9, 10))
	entries := make([]MaskEntry, 100)
	for i := range entries {
		v := make([]byte, 20)
		for j := range v {
			v[j] = byte('a' + r.IntN(26))
		}
		entries[i] = MaskEntry{Name: "S", Value: v}
	}
	for b.Loop() {
		NewMaskTable(entries)
	}
}

// TestMaskBrowserEncodings checks the encodings that browsers and JavaScript really
// produce, using encoders written here from the published rules (not the masker's
// own form list): JS encodeURI/encodeURIComponent, HTML form encoding, the URL
// percent-encode sets a browser applies to the query, path, fragment and userinfo,
// and DOM serialization of text and attribute values. Both hex cases.
func TestMaskBrowserEncodings(t *testing.T) {
	values := map[string]string{
		"V_CANARY":  canary("APP_PASSWORD"),
		"V_TILDE":   "Tilde~Star*Pass99",
		"V_ASCII":   "a b+c/d?e#f@g:h;i=j[k]l|m^n`o{p}q\"r<s>t'u&v%w",
		"V_NBSP":    "naïve pass&phrase\"<x>",
		"V_UNICODE": "пароль-ключ-2026",
	}
	var entries []MaskEntry
	for n, v := range values {
		entries = append(entries, MaskEntry{Name: n, Value: []byte(v)})
	}
	tbl := NewMaskTable(entries)

	// Percent-encoding by rule: a byte is kept if it is in the "keep" set.
	enc := func(s, keep string, printableExcept bool, spacePlus, lower bool) string {
		var b strings.Builder
		for _, c := range []byte(s) {
			kept := strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", rune(c)) ||
				strings.IndexByte(keep, c) >= 0
			if printableExcept {
				kept = c >= '!' && c <= '~' && strings.IndexByte(keep, c) < 0
			}
			switch {
			case spacePlus && c == ' ':
				b.WriteString("+")
			case kept:
				b.WriteByte(c)
			case lower:
				b.WriteString(fmt.Sprintf("%%%02x", c))
			default:
				b.WriteString(fmt.Sprintf("%%%02X", c))
			}
		}
		return b.String()
	}
	type encoder struct {
		name string
		f    func(s string, lower bool) string
	}
	encoders := []encoder{
		{"encodeURIComponent", func(s string, l bool) string { return enc(s, "-_.!~*'()", false, false, l) }},
		{"encodeURI", func(s string, l bool) string { return enc(s, ";,/?:@&=+$-_.!~*'()#", false, false, l) }},
		{"form-urlencoded", func(s string, l bool) string { return enc(s, "*-._", false, true, l) }},
		{"URL query (special)", func(s string, l bool) string { return enc(s, "\"#<>'", true, false, l) }},
		{"URL query", func(s string, l bool) string { return enc(s, "\"#<>", true, false, l) }},
		{"URL path", func(s string, l bool) string { return enc(s, "\"#<>?^`{}", true, false, l) }},
		{"URL fragment", func(s string, l bool) string { return enc(s, "\"<>`", true, false, l) }},
		{"URL userinfo", func(s string, l bool) string { return enc(s, "\"#<>?^`{}/:;=@[\\]|", true, false, l) }},
		{"DOM text", func(s string, _ bool) string {
			var b strings.Builder
			for _, r := range s {
				switch r {
				case '&':
					b.WriteString("&amp;")
				case '<':
					b.WriteString("&lt;")
				case '>':
					b.WriteString("&gt;")
				case 0xA0:
					b.WriteString("&nbsp;")
				default:
					b.WriteRune(r)
				}
			}
			return b.String()
		}},
		{"DOM attribute", func(s string, _ bool) string {
			var b strings.Builder
			for _, r := range s {
				switch r {
				case '&':
					b.WriteString("&amp;")
				case '"':
					b.WriteString("&quot;")
				case 0xA0:
					b.WriteString("&nbsp;")
				default:
					b.WriteRune(r)
				}
			}
			return b.String()
		}},
	}
	for name, v := range values {
		for _, e := range encoders {
			for _, lower := range []bool{false, true} {
				text := "<a href=\"x?q=" + e.f(v, lower) + "&y=1\">"
				if out := tbl.MaskString(text); !strings.Contains(out, Marker(name)) {
					t.Errorf("%s via %s (lower hex %v): not masked", name, e.name, lower)
				}
			}
		}
	}
}
