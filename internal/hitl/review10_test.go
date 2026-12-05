package hitl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/profile"
)

// Profile names that point outside the profiles directory are refused, and nothing is made
// outside it.
func TestReviewCheckProfileRefusesEscapingNames(t *testing.T) {
	root := t.TempDir()
	store, err := profile.Open(profile.Options{Root: filepath.Join(root, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "Default", "Network"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../outside", "..", "a/../../outside", "/etc", "", ".", "x\x00y", `..\outside`} {
		if r, err := CheckProfile(context.Background(), store, CheckOptions{Profile: name, Site: "app.test"}); err == nil {
			t.Errorf("profile %q was checked: %+v", name, r)
		}
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Errorf("something was made outside the profiles directory: %v", entries)
	}
}

// A site that is a public suffix names no site: checking "com" must not report a sign-in from
// some other .com site's cookies.
func TestReviewCheckProfileAcceptsAPublicSuffix(t *testing.T) {
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fixtureProfile(t, store, "p", []row{
		{host: ".bank.com", name: "sid", secure: true, httpOnly: true, persistent: true, expires: now.Add(24 * time.Hour), encrypted: true},
	})
	for _, site := range []string{"com", "co.uk", "*.com"} {
		r, err := CheckProfile(context.Background(), store, CheckOptions{Profile: "p", Site: site, Now: func() time.Time { return now }})
		if err == nil && r.Status == StatusLive {
			t.Errorf("site %q: %s", site, r.Summary())
		}
	}
}

// url_matches runs on Go's linear-time engine: a pattern that backtracking engines take
// exponential time on, against a long address, returns at once.
func TestReviewURLMatchesIsLinearTime(t *testing.T) {
	c, err := ParseUntil(`url_matches:^(a+)+$`, "https://app.test/login")
	if err != nil {
		t.Fatal(err)
	}
	tabs := []Tab{{URL: strings.Repeat("a", 50000) + "!"}}
	start := time.Now()
	if c.Match(tabs, nil) {
		t.Error("matched")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("matching took %s", d)
	}
	if _, err := ParseUntil("url_matches:"+strings.Repeat("(a{1000}){1000}", 3), "https://app.test/login"); err == nil {
		t.Error("an enormous repetition compiled")
	}
}

// A cookie condition looks at names on the named site only: a look-alike domain, a parent
// public suffix or another site's cookie of the same name does not satisfy it.
func TestReviewCookieConditionSiteBoundaries(t *testing.T) {
	c, err := ParseUntil("cookie:sid@app.test", "https://app.test/login")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"notapp.test", "app.test.evil.test", ".test", "xn--pp-8cd.test"} {
		if c.Match(nil, []CookieName{{Name: "sid", Domain: d}}) {
			t.Errorf("a sid cookie on %q satisfied cookie:sid@app.test", d)
		}
	}
	if !c.Match(nil, []CookieName{{Name: "sid", Domain: ".www.app.test"}}) {
		t.Error("a subdomain's cookie did not count")
	}
	if c.Match(nil, []CookieName{{Name: "SID", Domain: "app.test"}}) {
		t.Error("cookie names were compared without case")
	}
}
