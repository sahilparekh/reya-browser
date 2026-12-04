package vault

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

// maskedIn masks text with a table of the one value and fails if any of the given
// pieces of it still shows.
func maskedIn(t *testing.T, value, text string, pieces ...string) {
	t.Helper()
	tbl := NewMaskTable([]MaskEntry{{Name: "V", Value: []byte(value)}})
	out := tbl.MaskString(text)
	if !strings.Contains(out, Marker("V")) {
		t.Errorf("nothing masked in %q", text)
	}
	for _, p := range pieces {
		if strings.Contains(out, p) {
			t.Errorf("%q still shows in %q", p, out)
		}
	}
}

// What a browser's URL parser makes of a raw value a page concatenates into an http(s)
// URL. The expected serializations are written out by hand from the URL standard.
func TestMaskURLParserForms(t *testing.T) {
	for _, c := range []struct {
		name, value, url string
		pieces           []string
	}{
		{"path: backslash becomes slash, '%' kept, space and quote encoded",
			"Pq7Rw3 +&%\"\\é€~Tz9Kx4Vb",
			"https://app.test/x/Pq7Rw3%20+&%%22/%C3%A9%E2%82%AC~Tz9Kx4Vb/end",
			[]string{"Pq7Rw3", "Tz9Kx4Vb"}},
		{"path: the same, lower-case hex",
			"Pq7Rw3 +&%\"\\é€~Tz9Kx4Vb",
			"https://app.test/x/Pq7Rw3%20+&%%22/%c3%a9%e2%82%ac~Tz9Kx4Vb/end",
			[]string{"Pq7Rw3", "Tz9Kx4Vb"}},
		{"path: backslashes only",
			`back\slash\pass-77`,
			"https://app.test/x/back/slash/pass-77/end",
			[]string{"back/slash", "slash/pass"}},
		{"path: tabs and newlines are dropped",
			"Pass\tword\n12345\r!",
			"https://app.test/x/Password12345!/end",
			[]string{"Password12345"}},
		{"path: ^ ` { } encoded, ' | kept",
			"caret^tick`{brace}'pipe|",
			"https://app.test/x/caret%5Etick%60%7Bbrace%7D'pipe|/end",
			[]string{"caret%5Etick", "brace%7D'pipe"}},
		{"path: ^ kept by older parsers",
			"caret^tick`{brace}'pipe|",
			"https://app.test/x/caret^tick%60%7Bbrace%7D'pipe|/end",
			[]string{"caret^tick", "brace%7D'pipe"}},
		{"path: non-ASCII as UTF-8 bytes",
			"пароль ключ 2026",
			"https://app.test/x/%D0%BF%D0%B0%D1%80%D0%BE%D0%BB%D1%8C%20%D0%BA%D0%BB%D1%8E%D1%87%202026/end",
			[]string{"%D0%BF%D0%B0%D1%80"}},
		{"path: '?' moves the rest into the query, with the query's set",
			"first-part?second part'x",
			"https://app.test/x/first-part?second%20part%27x/end",
			[]string{"first-part", "second%20part"}},
		{"path: '#' moves the rest into the fragment; the request URL ends before it",
			"head-part-1#tail part",
			"https://app.test/x/head-part-1",
			[]string{"head-part-1"}},
		{"path: '#', the page URL keeps the fragment",
			"head-part-1#tail part`",
			"https://app.test/x/head-part-1#tail%20part%60/end",
			[]string{"head-part-1", "tail%20part"}},
		{"path: a dot segment pops what precedes it",
			"Hidden-01/../Visible-tail-99",
			"https://app.test/x/Visible-tail-99/end",
			[]string{"Visible-tail-99"}},
		{"path: a leading dot segment pops the page's segment",
			`..\Visible-tail-99`,
			"https://app.test/Visible-tail-99/end",
			[]string{"Visible-tail-99"}},
		{"path: dot segments spelt with %2e, and '.' segments dropped",
			"keep-me-1/./%2E%2e/Visible-tail-99/.",
			"https://app.test/x/Visible-tail-99/end",
			[]string{"Visible-tail-99"}},
		{"path: a value glued to the page's segment",
			"tail-of-seg/../Visible-tail-99",
			"https://app.test/x/Visible-tail-99/end",
			[]string{"Visible-tail-99"}},
		{"query: the special-query set, '#' starts the fragment",
			`q-part one'"<x>#frag two"`,
			"https://app.test/q?v=q-part%20one%27%22%3Cx%3E#frag%20two%22",
			[]string{"q-part%20one", "frag%20two"}},
		{"query: a request URL has no fragment",
			"q-part-one-1#frag",
			"https://app.test/q?v=q-part-one-1",
			[]string{"q-part-one-1"}},
		{"fragment: '#' kept, trailing spaces trimmed at the end of a URL",
			"frag #value `x` ",
			"https://app.test/f#frag%20#value%20%60x%60",
			[]string{"frag%20#value"}},
	} {
		t.Run(c.name, func(t *testing.T) { maskedIn(t, c.value, c.url, c.pieces...) })
	}
}

// Base64 of the value (standard and URL-safe, padded or not, whole or inside a longer
// blob) through the percent-encoders browsers and Go apply: '+', '/', '=' escaped, or
// only '/', in both hex cases. Hex is alphanumeric, so every encoder keeps it.
func TestMaskPercentEncodedBase64(t *testing.T) {
	const value = "Pq7Rw3 +&%\"\\é€~Tz9Kx4Vb"
	std := base64.StdEncoding.EncodeToString([]byte(value))
	if !strings.ContainsAny(std, "+/") || !strings.Contains(std, "=") {
		t.Fatalf("the test value's base64 needs '+' or '/', and '=': %s", std)
	}
	lowerHex := func(s string) string {
		b := []byte(s)
		for i := 0; i+2 < len(b); i++ {
			if b[i] == '%' {
				b[i+1], b[i+2] = strings.ToLower(string(b[i+1]))[0], strings.ToLower(string(b[i+2]))[0]
				i += 2
			}
		}
		return string(b)
	}
	core := strings.TrimRight(std, "=")
	core = core[4 : len(core)-4]
	blob := base64.StdEncoding.EncodeToString([]byte("alice:" + value + ":tail"))
	blobCore := blob[12 : len(blob)-12]
	for _, c := range []struct{ name, text string }{
		{"encodeURIComponent", "b64=" + url.QueryEscape(std)},
		{"lower-case hex", "b64=" + lowerHex(url.QueryEscape(std))},
		{"no padding", "b64=" + url.QueryEscape(strings.TrimRight(std, "="))},
		{"PathEscape", "/p/" + url.PathEscape(std) + "/end"},
		{"PathEscape, lower-case hex", "/p/" + lowerHex(url.PathEscape(std)) + "/end"},
		{"URL-safe, padded", "b64u=" + url.QueryEscape(base64.URLEncoding.EncodeToString([]byte(value)))},
		{"inside a longer blob", "auth=" + url.QueryEscape(blob)},
		{"inside a longer blob, lower-case hex", "auth=" + lowerHex(url.QueryEscape(blob))},
	} {
		t.Run(c.name, func(t *testing.T) {
			pieces := []string{url.QueryEscape(core), lowerHex(url.QueryEscape(core)), url.PathEscape(core)}
			if strings.HasPrefix(c.name, "inside") {
				pieces = []string{url.QueryEscape(blobCore), lowerHex(url.QueryEscape(blobCore))}
			}
			maskedIn(t, value, c.text, pieces...)
		})
	}
}
