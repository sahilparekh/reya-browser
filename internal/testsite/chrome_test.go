package testsite

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// findChrome returns a Chrome/Chromium binary for the harness self-test, or "" if none is installed.
// REYA_TEST_CHROME overrides discovery.
func findChrome() string {
	if p := os.Getenv("REYA_TEST_CHROME"); p != "" {
		return p
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// TestChromeLoadsFixtures proves the harness contract with a real browser: Chrome reaches the
// port-free https:// and http:// fixture URLs through the proxy and accepts the pinned certificate.
func TestChromeLoadsFixtures(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium found; set REYA_TEST_CHROME to run this test")
	}
	if testing.Short() {
		t.Skip("skipping browser test in -short mode")
	}
	s := Start(t)
	for _, u := range []string{"https://app.test/", "http://idp.test/"} {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		args := append([]string{
			"--headless=new",
			"--user-data-dir=" + t.TempDir(),
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-gpu",
			"--no-sandbox", // CI containers lack user namespaces; this is a throwaway test profile
			// Never the real keychain: without these macOS raises a "wants to use Chromium Safe Storage"
			// password prompt for every launch (four were left queued on the host on 2026-12-23).
			"--use-mock-keychain",
			"--password-store=basic",
			"--dump-dom",
		}, s.ChromeFlags()...)
		out, err := exec.CommandContext(ctx, chrome, append(args, u)...).Output()
		cancel()
		if err != nil {
			t.Fatalf("chrome %s: %v", u, err)
		}
		host := strings.TrimSuffix(strings.SplitN(u, "://", 2)[1], "/")
		if !strings.Contains(string(out), "<h1>"+host+"</h1>") {
			t.Errorf("%s: fixture heading not found in DOM:\n%s", u, out)
		}
	}
}
