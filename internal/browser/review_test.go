package browser

// Review tests. Scripts executed here are written by the test into t.TempDir(); nothing outside
// it is run.

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

// TestReviewValidatorBypasses tries spellings of forbidden switches that Chrome still honours.
func TestReviewValidatorBypasses(t *testing.T) {
	refused := []string{
		"-disable-popup-blocking",
		"--enable-automation=0",
		"--disable-features= site-per-process ",
		"--disable-features=SITE-PER-PROCESS",
		"--disable-features=Foo,,IsolateOrigins,Bar",
		"--remote-debugging-port",
		"-remote-debugging-port=0",
		"--remote-debugging-address=0.0.0.0",
		"-user-data-dir=/tmp/x",
		"--headless=new",
		"-headless",
		"--use-gl=SwiftShader",
		"--enable-blink-features=Foo,automationcontrolled",
	}
	for _, a := range refused {
		if err := ValidateExtraArgs([]string{a}, false); action.CodeOf(err) != CodeArgForbidden {
			t.Errorf("%q accepted: %v", a, err)
		}
	}
	// Not switches at all: Chrome would treat them as URLs/positional args, and the validator
	// refuses them as invalid.
	for _, a := range []string{"9222", "---enable-automation", "enable-automation"} {
		if err := ValidateExtraArgs([]string{a}, true); action.CodeOf(err) != CodeArgInvalid {
			t.Errorf("%q: %v, want %s", a, err, CodeArgInvalid)
		}
	}
	// The two-argument form "--remote-debugging-port 9222" is refused (first by name).
	if err := ValidateExtraArgs([]string{"--remote-debugging-port", "9222"}, false); err == nil {
		t.Error("space form accepted")
	}
}

// TestReviewFeatureTrialSuffixBypass demonstrates a BUG (validator bypass).
//
// Chrome's --disable-features / --enable-features entries may carry a field-trial suffix,
// "Feature<Trial" (and enable entries also ":param/value"). Chrome strips the suffix and still
// overrides the feature, but LookupFlag compares the whole item, so these slip through without
// allow_unsafe_args.
func TestReviewFeatureTrialSuffixBypass(t *testing.T) {
	for _, a := range []string{
		"--disable-features=ThirdPartyStoragePartitioning<Study",
		"--disable-features=IsolateOrigins<Study",
		"--disable-features=site-per-process<Study",
	} {
		if err := ValidateExtraArgs([]string{a}, false); action.CodeOf(err) != CodeArgForbidden {
			t.Errorf("BUG: %q accepted without allow_unsafe_args", a)
		}
	}
}

// TestReviewBlinkMergeKeepsAutomationControlled: no user input can drop AutomationControlled from
// the single --disable-blink-features switch, and only one such switch is emitted.
func TestReviewBlinkMergeKeepsAutomationControlled(t *testing.T) {
	for _, extra := range [][]string{
		{"--disable-blink-features="},
		{"--disable-blink-features"},
		{"-disable-blink-features=Foo"},
		{"--disable-blink-features=Foo", "--disable-blink-features=Bar"},
		{"--disable-blink-features= ,AutomationControlled, "},
	} {
		f, err := BuildFlags(FlagOptions{UserDataDir: testpath.Abs("/p/u"), ExtraArgs: extra, Host: HostInfo{GOOS: "linux", ShmBytes: 1 << 40}})
		if err != nil {
			t.Fatalf("%q: %v", extra, err)
		}
		var blink []string
		for _, a := range f.Args {
			if n, _, _ := splitSwitch(a); n == "disable-blink-features" {
				blink = append(blink, a)
			}
		}
		if len(blink) != 1 || !strings.HasPrefix(blink[0], "--disable-blink-features=AutomationControlled") {
			t.Errorf("%q → %q", extra, blink)
		}
	}
}

// TestReviewBaseFlagsNeverForbidden: across hosts, no base flag is on the stealth spec's
// forbidden list except the host-managed ones, and those only on Linux when needed.
func TestReviewBaseFlagsNeverForbidden(t *testing.T) {
	stealthForbidden := []string{"enable-automation", "disable-popup-blocking", "disable-ipc-flooding-protection",
		"enable-unsafe-swiftshader", "disable-extensions", "disable-component-update", "disable-default-apps",
		"disable-component-extensions-with-background-pages", "disable-site-isolation-trials", "remote-debugging-port",
		"remote-allow-origins", "user-agent", "disable-background-timer-throttling", "disable-backgrounding-occluded-windows",
		"disable-renderer-backgrounding", "disable-features", "disable-gpu", "use-gl"}
	for _, goos := range []string{"darwin", "linux", "freebsd"} {
		for _, headless := range []bool{false, true} {
			f, err := BuildFlags(FlagOptions{UserDataDir: testpath.Abs("/p/u"), Headless: headless, Host: HostInfo{GOOS: goos, ShmBytes: 1 << 40}})
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range f.Args {
				n, v, _ := splitSwitch(a)
				// The only features turned off are the one that makes new tabs read a zero outer
				// window size and the one that hides the pages of a covered window on Windows;
				// a page sees nothing else of either.
				if n == "disable-features" && v == strings.Join(DisabledFeatures, ",") {
					continue
				}
				if slices.Contains(stealthForbidden, n) {
					t.Errorf("%s headless=%v: base flag %s is forbidden", goos, headless, a)
				}
			}
			if !slices.Contains(f.Args, "--remote-debugging-pipe") || len(f.Detectable) != 0 {
				t.Errorf("%s: %+v", goos, f)
			}
		}
	}
}

// TestReviewTLSFlagsReleaseSpellings: in a release build every spelling of the TLS-bypass
// switches is refused, with or without allow_unsafe_args.
func TestReviewTLSFlagsReleaseSpellings(t *testing.T) {
	defer func(old func() bool) { testBuild = old }(testBuild)
	testBuild = func() bool { return false }
	for _, a := range []string{"-ignore-certificate-errors", "--ignore-certificate-errors=1", "--ignore-ssl-errors",
		"-allow-insecure-localhost", "--ignore-certificate-errors-spki-list=a,b"} {
		if err := ValidateExtraArgs([]string{a}, true); action.CodeOf(err) != CodeArgForbidden {
			t.Errorf("release build accepted %q: %v", a, err)
		}
		if _, err := BuildFlags(FlagOptions{UserDataDir: testpath.Abs("/p/u"), ExtraArgs: []string{a}, AllowUnsafeArgs: true,
			Host: HostInfo{GOOS: "darwin"}}); err == nil {
			t.Errorf("BuildFlags accepted %q in a release build", a)
		}
	}
}

func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestReviewProbeTimeout: a binary that never answers --version is killed after ProbeTimeout
// and reported unusable; discovery does not hang.
func TestReviewProbeTimeout(t *testing.T) {
	skipVersionProbeOnWindows(t, "it runs a shell script as the browser")
	if testing.Short() {
		t.Skip("takes ProbeTimeout")
	}
	bin := writeScript(t, filepath.Join(t.TempDir(), "chrome"), "exec sleep 30")
	start := time.Now()
	_, err := Resolve(context.Background(), DiscoverOpts{BrowserPath: bin})
	if took := time.Since(start); took > ProbeTimeout+3*time.Second {
		t.Fatalf("probe took %s", took)
	}
	if action.CodeOf(err) != CodeNotFound || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("err = %v", err)
	}
}

// TestReviewProbeCacheInvalidation: rewriting the binary (new size) invalidates the cached
// version, and a failed probe is not cached.
func TestReviewProbeCacheInvalidation(t *testing.T) {
	skipVersionProbeOnWindows(t, "it runs a shell script as the browser")
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "chrome")
	writeScript(t, bin, "echo 'Google Chrome 140.0.1.2'")
	if out, err := cachedProbe(ctx, bin); err != nil || !strings.Contains(out, "140.0.1.2") {
		t.Fatalf("%q %v", out, err)
	}
	writeScript(t, bin, "echo 'Google Chrome 141.0.1.2 (updated)'")
	if out, err := cachedProbe(ctx, bin); err != nil || !strings.Contains(out, "141.0.1.2") {
		t.Fatalf("stale cache after update: %q %v", out, err)
	}
	failing := writeScript(t, filepath.Join(t.TempDir(), "chrome"), "exit 3")
	if _, err := cachedProbe(ctx, failing); err == nil {
		t.Fatal("failing probe succeeded")
	}
	writeScript(t, failing, "echo 'Google Chrome 150.0.0.1'; exit 0  ") // same path, new size
	if out, err := cachedProbe(ctx, failing); err != nil || !strings.Contains(out, "150") {
		t.Fatalf("after fix: %q %v", out, err)
	}
}

// TestReviewNonExecutablesNeverRun: directories, non-executable files and missing paths given
// as browser_path are refused without running anything.
func TestReviewNonExecutablesNeverRun(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "dir.app")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(tmp, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\necho Google Chrome 140.0.0.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := realHost()
	var probed []string
	h.probe = func(_ context.Context, p string) (string, error) { probed = append(probed, p); return "", nil }
	for _, p := range []string{dir, plain, filepath.Join(tmp, "missing"), "definitely-not-on-path-xyz"} {
		_, err := resolve(context.Background(), h, DiscoverOpts{BrowserPath: p})
		if action.CodeOf(err) != CodeNotFound {
			t.Errorf("%s: %v", p, err)
		}
	}
	if len(probed) != 0 {
		t.Errorf("probed %v", probed)
	}
}

// TestReviewOutputLimit demonstrates a BUG: a huge --version output should be truncated to 4 KiB,
// but limitedBuffer embeds bytes.Buffer, whose promoted ReadFrom is what os/exec's io.Copy uses,
// so the limiting Write is bypassed and the whole output is buffered.
func TestReviewOutputLimit(t *testing.T) {
	skipVersionProbeOnWindows(t, "it runs a shell script as the browser")
	bin := writeScript(t, filepath.Join(t.TempDir(), "chrome"),
		"echo 'Google Chrome 140.0.0.1'; head -c 1000000 /dev/zero | tr '\\0' 'x'")
	out, err := probeVersion(context.Background(), bin)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 4096 {
		t.Fatalf("output %d bytes", len(out))
	}
}
