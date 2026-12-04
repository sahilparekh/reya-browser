package network

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func canary(s string) string {
	var b strings.Builder
	b.WriteString("ZQX")
	for _, r := range s {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	b.WriteString("QXZ")
	return b.String()
}

// FuzzReviewNoSecretSurvivesWellFormedInput: a secret placed in a sensitive
// header, query parameter, fragment, JSON key at any depth, form field or
// multipart field never appears in the output, whatever its case or nesting.
func FuzzReviewNoSecretSurvivesWellFormedInput(f *testing.F) {
	f.Add("hunter2", uint8(0), uint8(3))
	f.Add("a b&c=d\"e\\", uint8(5), uint8(40))
	f.Add("é\u0000\n", uint8(9), uint8(1))
	red := NewRedactor(RedactRules{}, nil)
	keys := []string{"password", "Token", "ACCESS_TOKEN", "client_secret", "apikey", "sig", "X-Amz-Signature", "otp", "pwd", "id_token"}
	f.Fuzz(func(t *testing.T, secret string, k, depth uint8) {
		c := canary(secret)
		key := keys[int(k)%len(keys)]
		// URL query, fragment and percent-encoded key.
		for _, u := range []string{
			"https://h.test/p?a=1&" + key + "=" + url.QueryEscape(c) + "&b=2",
			"https://h.test/p#" + key + "=" + url.QueryEscape(c),
			"https://h.test/p?" + url.QueryEscape(key) + "=" + c,
		} {
			if out, _ := red.URL(u); strings.Contains(out, c) {
				t.Fatalf("URL %q -> %q", u, out)
			}
		}
		// Headers.
		for _, name := range []string{"authorization", "Cookie", "Set-Cookie", "X-Api-Key", "x-csrf-token"} {
			if out, _ := red.Header(name, "Bearer "+c); strings.Contains(out, c) {
				t.Fatalf("header %s -> %q", name, out)
			}
			if out, _ := red.Header(name, "a="+c+"; b=2"); strings.Contains(out, c) {
				t.Fatalf("header %s -> %q", name, out)
			}
		}
		// JSON at depth.
		d := int(depth) % 100
		body := strings.Repeat(`{"x":[`, d) + `{"` + key + `":"` + c + `"}` + strings.Repeat(`]}`, d)
		if out, _ := red.Body("application/json", "https://h.test/api", []byte(body)); strings.Contains(string(out), c) {
			t.Fatalf("json depth %d -> %.100s", d, out)
		}
		// Form and multipart.
		if out, _ := red.Body("application/x-www-form-urlencoded", "", []byte("u=1&"+key+"="+url.QueryEscape(c))); strings.Contains(string(out), c) {
			t.Fatalf("form -> %s", out)
		}
		mp := "--B\r\nContent-Disposition: form-data; name=\"" + key + "\"\r\n\r\n" + c + "\r\n--B--\r\n"
		if out, _ := red.Body("multipart/form-data; boundary=B", "", []byte(mp)); strings.Contains(string(out), c) {
			t.Fatalf("multipart -> %q", out)
		}
	})
}

// FuzzReviewQueryAndMatchers: parsing a query and matching never panics, and
// a compiled filter and URL matcher agree with themselves on any URL.
func FuzzReviewQueryAndMatchers(f *testing.F) {
	f.Add("**/api/**", "2xx-3xx", "-30s", "n12", "/a(b)/", "https://app.test/api/x?y=1")
	f.Add("{a,b}*?", "!4xx,failed", "2024-01-02T03:04:05Z", "", "q", "")
	f.Add("/(/", "2yy", "x", "n-1", "\x00", "\xff")
	now := time.Unix(1_700_000_000, 0)
	f.Fuzz(func(t *testing.T, urlPat, status, since, after, q, u string) {
		flt, err := ParseQuery(Query{URL: urlPat, Status: status, Since: since, After: after, Q: q, Type: "api,!image"}, now)
		if err != nil {
			return
		}
		e := &Entry{ID: "r1", Seq: 1, UpdSeq: 1, Method: "GET", URL: u, Type: "fetch", Status: 200, State: StateDone}
		r := New(Config{})
		defer r.Close()
		addEntry(r, func(x *Entry) { x.URL = e.URL })
		r.List(flt)
		r.Entries(flt)
		if flt.URL != nil {
			a := flt.URL.Match(u)
			if b := flt.URL.Match(u); a != b {
				t.Fatal("matcher is not deterministic")
			}
			if flt.URL.Match(u) && !wildcardMatch(flt.URL.browserPattern(), u) && !flt.URL.IsRegexp() {
				t.Fatalf("browser pattern %q misses %q matched by %q", flt.URL.browserPattern(), u, urlPat)
			}
		}
	})
}
