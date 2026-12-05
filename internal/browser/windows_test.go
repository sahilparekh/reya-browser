package browser

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// skipVersionProbeOnWindows skips a test that needs `<binary> --version` to run: on Windows the
// version is read from the file, never by running it.
func skipVersionProbeOnWindows(t *testing.T, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("not on Windows: " + why)
	}
}

const (
	winChrome     = `C:\Program Files\Google\Chrome\Application\chrome.exe`
	winChromeX86  = `C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`
	winChromeUser = `C:\Users\u\AppData\Local\Google\Chrome\Application\chrome.exe`
	winBeta       = `C:\Program Files\Google\Chrome Beta\Application\chrome.exe`
	winChromium   = `C:\Users\u\AppData\Local\Chromium\Application\chrome.exe`
	winEdge       = `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`
)

var winEnv = map[string]string{
	"ProgramFiles":      `C:\Program Files`,
	"ProgramW6432":      `C:\Program Files`,
	"ProgramFiles(x86)": `C:\Program Files (x86)\`,
	"LOCALAPPDATA":      `C:\Users\u\AppData\Local`,
}

// TestWindowsTable resolves the Windows install locations from the environment, on any OS.
func TestWindowsTable(t *testing.T) {
	runDiscCases(t, []discCase{
		{
			name: "system chrome beats per-user and beta",
			host: fakeHost{goos: "windows", env: winEnv, files: map[string]string{
				winChromeUser: v140, winChrome: v140, winBeta: "Google Chrome Beta 141.0.1.2",
			}},
			wantPath: winChrome, wantSrc: SourceSystem,
			wantList: []string{winChrome, winChromeUser, winBeta},
		},
		{
			name:     "32-bit install",
			host:     fakeHost{goos: "windows", env: winEnv, files: map[string]string{winChromeX86: v140}},
			wantPath: winChromeX86, wantSrc: SourceSystem,
		},
		{
			name:     "per-user chromium",
			host:     fakeHost{goos: "windows", env: winEnv, files: map[string]string{winChromium: "Chromium 140.0.7339.80"}},
			wantPath: winChromium, wantSrc: SourceSystem,
		},
		{
			name:     "edge only when allowed",
			host:     fakeHost{goos: "windows", env: winEnv, files: map[string]string{winEdge: "Microsoft Edge 140.0.3485.54"}},
			opts:     DiscoverOpts{AllowEdge: true},
			wantPath: winEdge, wantSrc: SourceSystem,
		},
		{
			name:     "edge refused by default",
			host:     fakeHost{goos: "windows", env: winEnv, files: map[string]string{winEdge: "Microsoft Edge 140.0.3485.54"}},
			wantCode: CodeNotFound,
		},
		{
			name: "relative environment values are ignored",
			host: fakeHost{goos: "windows", env: map[string]string{"ProgramFiles": `Program Files`},
				files: map[string]string{`Program Files\Google\Chrome\Application\chrome.exe`: v140}},
			wantCode: CodeNotFound,
		},
	})
}

func TestWindowsRootsDeduplicated(t *testing.T) {
	got := windowsRoots(func(k string) string { return winEnv[k] })
	want := []string{`C:\Program Files`, `C:\Program Files (x86)`, `C:\Users\u\AppData\Local`}
	if !slices.Equal(got, want) {
		t.Fatalf("roots %q, want %q", got, want)
	}
}

func TestProductFromPath(t *testing.T) {
	for path, want := range map[string]string{
		winChrome:   "Google Chrome",
		winBeta:     "Google Chrome Beta",
		winChromium: "Chromium",
		winEdge:     "Microsoft Edge",
		`C:\Users\u\AppData\Local\reya-browser\cache\engines\cft\140.0.7339.80\win64\chrome-win64\chrome.exe`: "Google Chrome for Testing",
	} {
		if got := productFromPath(path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
		if got := channelFromVersion(productFromPath(path) + " 140.0.0.1"); got == "" {
			t.Errorf("%s: no channel", path)
		}
	}
}

// TestVersionBeside reads the version from the versioned directory or manifest beside the
// executable, picking the highest.
func TestVersionBeside(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"139.0.7258.155", "140.0.7339.80", "SetupMetrics", "1.2.3"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"140.0.7339.9.manifest", "chrome.exe", "141.0.0.1.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := versionBeside(dir); got != "140.0.7339.80" {
		t.Fatalf("versionBeside = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "141.0.7390.1.manifest"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := versionBeside(dir); got != "141.0.7390.1" {
		t.Fatalf("versionBeside with manifest = %q", got)
	}
	if got := versionBeside(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("missing dir: %q", got)
	}
}

// TestFileVersionOutputWindows reads a real executable's version resource where one exists.
func TestFileVersionOutputWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		if _, err := FileVersionOutput("x"); err == nil {
			t.Fatal("FileVersionOutput works off Windows")
		}
		return
	}
	// notepad.exe carries a version resource on every Windows.
	exe := filepath.Join(os.Getenv("SystemRoot"), "System32", "notepad.exe")
	if _, err := os.Stat(exe); err != nil {
		t.Skip("no notepad.exe: " + err.Error())
	}
	out, err := FileVersionOutput(exe)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := parseVersion(out); !ok {
		t.Fatalf("unparsable %q", out)
	}
}

// TestWindowsFlags: a Windows host gets none of the Unix-only switches, and the sandbox stays on
// even for an administrator.
func TestWindowsFlags(t *testing.T) {
	f, err := BuildFlags(FlagOptions{UserDataDir: udd, Host: HostInfo{GOOS: "windows", Root: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range f.Args {
		switch a {
		case "--no-sandbox", "--disable-dev-shm-usage", "--password-store=basic", "--use-mock-keychain", "--no-startup-window":
			t.Errorf("Windows launch has %s", a)
		}
	}
	if len(f.Warnings) != 0 {
		t.Errorf("warnings %q", f.Warnings)
	}
}
