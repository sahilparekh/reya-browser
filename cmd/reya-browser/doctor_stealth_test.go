package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/stealth/detect"
)

// fakeStealthReport is a run with a check of each outcome. On Windows in headless mode
// identity.platform-version is a known limitation (fakeExpectedFailures); automation.webdriver
// failing is not.
func fakeStealthReport(unexpected bool) *detect.Report {
	rep := &detect.Report{Mode: "headless", Browser: "Chrome/140.0.7339.80", OS: "windows",
		Persona: detect.PersonaSummary{Locale: "de-DE", Timezone: "Asia/Tokyo", Screen: "1920x1080@1", Window: "1600x900"},
		Checks: []detect.Check{
			{ID: "automation.globals", Group: "automation", Status: detect.Pass, Evidence: "none"},
			{ID: "environment.window-frame", Group: "environment", Status: detect.Known, Evidence: "outer = inner",
				Note: "a headless window has no frame"},
			{ID: "environment.webgl", Group: "environment", Status: detect.NA, Evidence: "-"},
			{ID: "identity.platform-version", Group: "identity", Status: detect.Fail, Evidence: `"" in 8 contexts`,
				Note: "the platform version is empty"},
			{ID: "identity.timezone", Group: "identity", Status: detect.Pass, Evidence: "Asia/Tokyo"},
		}}
	if unexpected {
		rep.Checks = append(rep.Checks, detect.Check{ID: "automation.webdriver", Group: "automation", Status: detect.Fail,
			Evidence: "navigator.webdriver true\nin 3 contexts", Note: "pages see automation"})
	}
	return rep
}

// fakeExpectedFailures makes identity.platform-version, headless on Windows, the one known
// limitation for the rest of the test.
func fakeExpectedFailures(t *testing.T) {
	saved := expectedFailure
	t.Cleanup(func() { expectedFailure = saved })
	expectedFailure = func(mode, goos, id string) (string, bool) {
		if mode == "headless" && goos == "windows" && id == "identity.platform-version" {
			return "the headless identity presents an empty Windows platform version", true
		}
		return "", false
	}
}

// The text report has one line per group with its counts, then each failed check with what was
// observed and whether it is a known limitation; the exit status is 1 only for an unexpected
// failure. --json carries the same verdicts and the suite's own report.
func TestDoctorStealthRendering(t *testing.T) {
	fakeExpectedFailures(t)
	base := stealthReport{Version: version, Mode: "headless", Groups: []stealthGroup{}, Failures: []stealthFailure{},
		Browser: stealthBrowser{Path: "/opt/chrome"}, Notes: []string{"proxy.default is set: ..."}}

	var out bytes.Buffer
	if code := printStealth(fillStealth(base, fakeStealthReport(true)), false, &out); code != 1 {
		t.Errorf("exit %d with an unexpected failure, want 1", code)
	}
	text := out.String()
	for _, want := range []string{
		"Chrome/140.0.7339.80, headless, on windows",
		"browser /opt/chrome",
		"note: proxy.default is set",
		"FAIL  automation   1 passed, 1 failed",
		"OK    environment  0 passed, 0 failed, 1 accepted tell(s), 1 not applicable",
		"WARN  identity     1 passed, 1 failed",
		"automation.webdriver (UNEXPECTED)",
		"observed: navigator.webdriver true in 3 contexts",
		"why: pages see automation",
		"identity.platform-version (known limitation)",
		"known because: the headless identity presents an empty Windows platform version",
		"environment.window-frame: a headless window has no frame",
		"1 check(s) failed unexpectedly",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text report lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "\n") > 40 {
		t.Errorf("text report too long:\n%s", text)
	}

	out.Reset()
	if code := printStealth(fillStealth(base, fakeStealthReport(false)), false, &out); code != 0 {
		t.Errorf("exit %d with only known limitations failing, want 0\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "no unexpected failure (1 known limitation(s))") {
		t.Errorf("text report:\n%s", out.String())
	}

	// The same failure on another OS is not a known limitation.
	rep := fakeStealthReport(false)
	rep.OS = "darwin"
	out.Reset()
	if code := printStealth(fillStealth(base, rep), false, &out); code != 1 || !strings.Contains(out.String(), "identity.platform-version (UNEXPECTED)") {
		t.Errorf("exit %d:\n%s", code, out.String())
	}

	out.Reset()
	if code := printStealth(fillStealth(base, fakeStealthReport(true)), true, &out); code != 1 {
		t.Errorf("--json: exit %d, want 1", code)
	}
	var got stealthReport
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if got.OK || len(got.Groups) != 3 || len(got.Failures) != 2 || got.Report == nil || len(got.Report.Checks) != 6 {
		t.Errorf("JSON report: %+v", got)
	}
	for _, f := range got.Failures {
		if f.Expected != (f.ID == "identity.platform-version") || (f.Expected && f.Reason == "") || f.Observed == "" {
			t.Errorf("failure %+v", f)
		}
	}
}

// stealthTestEnv is a doctor environment with a valid configuration and a browser found.
func stealthTestEnv(t *testing.T, path string) doctorEnv {
	dirs := testDirs(t)
	cfg := config.Default(dirs)
	return doctorEnv{
		load: func() (*config.Loaded, error) { return &config.Loaded{Config: cfg}, nil },
		dirs: func() (config.Dirs, error) { return dirs, nil },
		discover: func(context.Context, config.Browser, string) (browser.Binary, []string, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: path}, nil, nil
		},
	}
}

// Exit statuses of doctor --stealth: the report's verdict (0 or 1), and 2 for a usage error, no
// browser, a browser that does not start, a run that times out. The run gets the browser
// discovery found, headless unless --headed, and a temporary directory that is gone afterwards.
func TestDoctorStealthExitCodes(t *testing.T) {
	fakeExpectedFailures(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp) // os.TempDir on Windows
	t.Setenv("TEMP", tmp)
	env := stealthTestEnv(t, "/opt/chrome")
	var seen detect.Options
	env.stealthRun = func(_ context.Context, o detect.Options) (*detect.Report, error) {
		seen = o
		if _, err := os.Stat(filepath.Dir(o.WorkDir)); err != nil {
			t.Errorf("no temporary directory during the run: %v", err)
		}
		return fakeStealthReport(false), nil
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := runDoctor(args, env, &out, &errb)
		return code, out.String(), errb.String()
	}

	if code, out, _ := run("--stealth"); code != 0 || !strings.Contains(out, "no unexpected failure") {
		t.Errorf("exit %d\n%s", code, out)
	}
	if seen.BrowserPath != "/opt/chrome" || !seen.Headless || seen.Persona == nil || seen.Display != nil ||
		!strings.HasPrefix(seen.WorkDir, tmp) {
		t.Errorf("options %+v", seen)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
	if seen.RecordDOM {
		t.Error("DOM recording without --record-dom")
	}
	if code, _, _ := run("--stealth", "--record-dom"); code != 0 || !seen.RecordDOM {
		t.Errorf("--record-dom: exit %d, options %+v", code, seen)
	}
	if code, _, errs := run("--record-dom"); code != 2 || !strings.Contains(errs, "--record-dom needs --stealth") {
		t.Errorf("--record-dom alone: exit %d %s", code, errs)
	}
	env.stealthRun = func(context.Context, detect.Options) (*detect.Report, error) { return fakeStealthReport(true), nil }
	if code, _, _ := run("--stealth", "--json"); code != 1 {
		t.Errorf("unexpected failure: exit %d, want 1", code)
	}

	// Usage.
	for _, args := range [][]string{{"--headed"}, {"--timeout", "1m"}, {"--stealth", "now"}, {"--stealth", "--timeout", "0s"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}

	// The browser does not start.
	env.stealthRun = func(context.Context, detect.Options) (*detect.Report, error) {
		return nil, stealthStartError{errors.New("BROWSER_LAUNCH_FAILED: it crashed")}
	}
	if code, _, errs := run("--stealth"); code != 2 || !strings.Contains(errs, "could not be started: BROWSER_LAUNCH_FAILED") {
		t.Errorf("exit %d: %s", code, errs)
	}
	code, out, _ := run("--stealth", "--json")
	var got stealthReport
	if err := json.Unmarshal([]byte(out), &got); code != 2 || err != nil || got.OK || !strings.Contains(got.Error, "it crashed") {
		t.Errorf("--json: exit %d %v\n%s", code, err, out)
	}

	// The run does not finish in time.
	env.stealthRun = func(ctx context.Context, _ detect.Options) (*detect.Report, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if code, _, errs := run("--stealth", "--timeout", "50ms"); code != 2 || !strings.Contains(errs, "did not finish within 50ms") {
		t.Errorf("exit %d: %s", code, errs)
	}

	// No browser.
	env.discover = func(context.Context, config.Browser, string) (browser.Binary, []string, error) {
		return browser.Binary{}, nil, errors.New("BROWSER_NOT_FOUND: no Chrome or Chromium browser found")
	}
	if code, _, errs := run("--stealth"); code != 2 || !strings.Contains(errs, "BROWSER_NOT_FOUND") {
		t.Errorf("exit %d: %s", code, errs)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
}

// doctor --stealth against a real Chrome: it starts, runs the suite on the local site, prints
// a report and leaves nothing behind. On a developer machine nothing fails unexpectedly; CI
// runners without a GPU show a software WebGL renderer, which the report rightly counts.
func TestDoctorStealthRealBrowser(t *testing.T) {
	path := chrometest.Require(t)
	if os.Getenv("REYA_TEST_CHROME_NO_SANDBOX") == "1" {
		t.Skip("doctor --stealth starts the browser as sessions do, with its sandbox")
	}
	browserslot.Acquire(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	env := stealthTestEnv(t, path)
	var out, errb bytes.Buffer
	code := runDoctor([]string{"--stealth", "--json"}, env, &out, &errb)
	var got stealthReport
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("exit %d, not JSON: %v\n%s\n%s", code, err, out.String(), errb.String())
	}
	if code == 2 || got.Report == nil {
		t.Fatalf("exit %d: %s", code, got.Error)
	}
	if got.Mode != "headless" || len(got.Groups) == 0 || len(got.Report.Checks) < 20 {
		t.Errorf("report: mode %s, %d groups, %d checks", got.Mode, len(got.Groups), len(got.Report.Checks))
	}
	for _, f := range got.Failures {
		t.Logf("failed: %s (expected %v): %s", f.ID, f.Expected, f.Observed)
	}
	if code != 0 && os.Getenv("CI") == "" {
		t.Errorf("exit %d: checks failed unexpectedly", code)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
}
