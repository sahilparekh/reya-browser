package page

import (
	"strings"
	"testing"
)

func FuzzReviewTargetsAndURLs(f *testing.F) {
	for _, s := range []string{"@e1", "e0", "@e-3", "css=#a", "xpath=//a", "text=Save", `role=button[name="x"]`, "role=", "(//a)[1]", "javascript:alert(1)", "chrome://settings", "file:///etc/passwd", "HTTP://X", "//evil.test", "https://a.test/#/x?y", "\x00", "https://[::1", "a.test:99999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseTarget(s, -1)
		_ = pageKey(s)
		if m, err := textMatcher("url", s); err == nil { // invalid UTF-8 included: see TestReviewTextMatcherPanicsOnInvalidUTF8
			_ = m(s)
		}
		u, err := normalizeURL(s)
		if err != nil {
			return
		}
		low := strings.ToLower(u)
		for _, bad := range []string{"javascript:", "chrome:", "view-source:", "blob:", "devtools:", "chrome-extension:"} {
			if strings.HasPrefix(low, bad) {
				t.Fatalf("normalizeURL(%q) allowed %q", s, u)
			}
		}
	})
}
