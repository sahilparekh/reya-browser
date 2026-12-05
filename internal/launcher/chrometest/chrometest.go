// Package chrometest starts a real, headless Chrome for integration tests.
//
// Tests skip cleanly when no Chrome is installed or in -short mode. The
// browser always runs headless with a fresh profile in the test's temp
// directory, routed to a fixture site (package testsite), and is closed when
// the test ends. It never touches a person's own profile, and Close only
// ends processes this harness started.
//
// REYA_TEST_CHROME names the browser binary to use instead of discovery.
// REYA_TEST_CHROME_NO_SANDBOX=1 adds --no-sandbox, for CI containers that
// lack user namespaces.
package chrometest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

var (
	findOnce sync.Once
	found    string
)

// Find returns the Chrome binary to test with, or "" when none is installed.
func Find() string {
	findOnce.Do(func() {
		if p := os.Getenv("REYA_TEST_CHROME"); p != "" {
			found = p
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if b, err := browser.Resolve(ctx, browser.DiscoverOpts{}); err == nil {
			found = b.Path
		}
	})
	return found
}

// Require returns the Chrome binary, or skips the test.
func Require(t testing.TB) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	p := Find()
	if p == "" {
		t.Skip("no Chrome or Chromium found; set REYA_TEST_CHROME to run this test")
	}
	return p
}

// Options returns launch options for a headless Chrome with an ephemeral
// profile under the test's temp directory, routed to site (if not nil).
func Options(t testing.TB, site *testsite.Site) launcher.Options {
	t.Helper()
	root := t.TempDir()
	o := launcher.Options{
		Path:          Require(t),
		Session:       "itest",
		EphemeralRoot: filepath.Join(root, "tmp"),
		ManagedRoots:  []string{root},
		Headless:      true,
		StartTimeout:  60 * time.Second,
	}
	if site != nil {
		o.ExtraArgs = append(o.ExtraArgs, site.ChromeFlags()...)
	}
	if os.Getenv("REYA_TEST_CHROME_NO_SANDBOX") == "1" {
		o.ExtraArgs = append(o.ExtraArgs, "--no-sandbox")
		o.AllowUnsafeArgs = true
	}
	return o
}

// Launch starts Chrome with o (forced headless) and closes it when the test
// ends.
func Launch(t testing.TB, o launcher.Options) *launcher.Browser {
	t.Helper()
	o.Headless = true
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	b, err := launcher.Launch(ctx, o)
	if err != nil {
		t.Fatalf("launch Chrome: %v", err)
	}
	t.Cleanup(func() {
		if _, err := b.Close(context.Background(), launcher.CloseOptions{}); err != nil {
			t.Errorf("close Chrome: %v", err)
		}
	})
	return b
}
