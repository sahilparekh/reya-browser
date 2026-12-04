package pace

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// FuzzReviewClassify checks that hostile observations never panic and that
// evidence stays short.
func FuzzReviewClassify(f *testing.F) {
	f.Add("https://shop.test/a?b=c", "https://shop.test/", 403, "Just a moment...", "verify you are human", "https://challenges.cloudflare.com/cdn-cgi/challenge-platform/turnstile", "120", true)
	f.Add("https://u:p@x.test/login", "", 429, "", "too many requests", "", "Fri, 04 Dec 2026 12:00:00 GMT", false)
	f.Fuzz(func(t *testing.T, u, req string, status int, title, text, frame, retry string, pw bool) {
		o := Observation{URL: u, RequestedURL: req, Status: status, Title: title, Text: text,
			FrameURLs: []string{frame}, ScriptURLs: []string{frame}, PasswordField: pw,
			Header: http.Header{"Retry-After": {retry}, "Server": {title}}, Now: time.Unix(1764849600, 0)}
		v := Classify(o)
		if v.Confidence < 0 || v.Confidence > 1 {
			t.Fatalf("confidence %v", v.Confidence)
		}
		for _, e := range v.Evidence {
			if len([]rune(e)) > 140 {
				t.Fatalf("evidence %d runes", len([]rune(e)))
			}
		}
		_ = v.Notice(u)
		r := Registrable(u)
		if strings.ContainsAny(r, "/@ ") {
			t.Fatalf("registrable %q", r)
		}
		if d, ok := ParseRetryAfter(retry, o.Now); ok && d < 0 {
			t.Fatalf("negative retry-after %s", d)
		}
	})
}
