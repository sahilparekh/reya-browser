package vault

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"unicode/utf16"
)

// TestMaskNestedAndCharsetForms checks the encodings software stacks on one another, and the
// other character encodings a page sends text in, with encoders written here or taken from the
// standard library (not the masker's own form list).
func TestMaskNestedAndCharsetForms(t *testing.T) {
	values := map[string]string{
		"V_PLAIN":   canary("APP_PASSWORD"),
		"V_SPECIAL": "p@ss w0rd\"\\<é>&+%1",
		"V_LATIN":   "naïve pass&phrase €5",
		"V_CYR":     "пароль-ключ-2026",
		"V_PIN":     "73104429",
	}
	var entries []MaskEntry
	for n, v := range values {
		entries = append(entries, MaskEntry{Name: n, Value: []byte(v)})
	}
	tbl := NewMaskTable(entries)

	uriComponent := func(s string) string {
		var b strings.Builder
		for _, c := range []byte(s) {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
				b.WriteByte(c)
			} else {
				b.WriteString("%" + strings.ToUpper(string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15])))
			}
		}
		return b.String()
	}
	lowerHex := func(s string) string {
		b := []byte(s)
		for i := 0; i+2 < len(b); i++ {
			if b[i] == '%' {
				copy(b[i+1:i+3], strings.ToLower(string(b[i+1:i+3])))
			}
		}
		return string(b)
	}
	jsonOf := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	u16 := func(s string, big bool) string {
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			if big {
				b = append(b, byte(u>>8), byte(u))
			} else {
				b = append(b, byte(u), byte(u>>8))
			}
		}
		return string(b)
	}
	latin := func(s string) (string, bool) {
		var b []byte
		for _, r := range s {
			switch {
			case r == '€':
				b = append(b, 0x80)
			case r <= 0xFF:
				b = append(b, byte(r))
			default:
				return "", false
			}
		}
		return string(b), true
	}

	for name, v := range values {
		forms := map[string]string{
			"query escape, twice":                      url.QueryEscape(url.QueryEscape(v)),
			"path escape of a query escape":            url.PathEscape(url.QueryEscape(v)),
			"query escape of a path escape":            url.QueryEscape(url.PathEscape(v)),
			"encodeURIComponent, twice":                uriComponent(uriComponent(v)),
			"encodeURIComponent of lower-case escapes": uriComponent(lowerHex(uriComponent(v))),
			"lower-case escapes of both layers":        lowerHex(uriComponent(lowerHex(uriComponent(v)))),
			"JSON in a JSON string":                    jsonOf(jsonOf(map[string]string{"key": v})),
			"JSON in JSON in an object":                jsonOf(map[string]string{"payload": jsonOf(map[string]string{"key": v})}),
			"JSON in a form field":                     "data=" + url.QueryEscape(jsonOf(map[string]string{"key": v})),
			"JSON through encodeURIComponent":          uriComponent(jsonOf(map[string]string{"key": v})),
			"btoa(encodeURIComponent(v))":              base64.StdEncoding.EncodeToString([]byte(uriComponent(v))),
			"base64url of the same, unpadded":          base64.RawURLEncoding.EncodeToString([]byte(uriComponent(v))),
			"base64url, unpadded":                      base64.RawURLEncoding.EncodeToString([]byte(v)),
			"form encoding with +":                     strings.ReplaceAll(uriComponent(v), "%20", "+"),
			"UTF-16LE":                                 u16(v, false),
			"UTF-16BE":                                 u16(v, true),
			"multipart part":                           "--b\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\n" + v + "\r\n--b--\r\n",
		}
		if l, ok := latin(v); ok && l != v {
			forms["windows-1252 bytes"] = l
			forms["windows-1252 form encoding"] = strings.ReplaceAll(uriComponent(l), "%20", "+")
			forms["windows-1252 in a query"] = url.QueryEscape(l)
		}
		for what, f := range forms {
			in := "before " + f + " after"
			out := tbl.MaskString(in)
			if !strings.Contains(out, Marker(name)) {
				t.Errorf("%s, %s: not masked: %q", name, what, out)
			}
			if !strings.HasPrefix(out, "before ") || !strings.HasSuffix(out, " after") {
				t.Errorf("%s, %s: the text around the value changed: %q", name, what, out)
			}
		}
	}
}

func TestWindows1252(t *testing.T) {
	if b, ok := windows1252("café €5 “x”"); !ok || string(b) != "caf\xe9 \x805 \x93x\x94" {
		t.Errorf("windows1252: %q %v", b, ok)
	}
	for _, s := range []string{"plain ascii", "пароль", "x\u0081y"} {
		if b, ok := windows1252(s); ok {
			t.Errorf("windows1252(%q) = %q, want none", s, b)
		}
	}
}
