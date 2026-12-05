package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
	"github.com/sahilparekh/reya-browser/internal/service"
)

// recordRunner fails every command and records it, so a test sees whether the service manager
// was asked anything.
type recordRunner struct{ calls []string }

func (r *recordRunner) Run(name string, args ...string) (string, error) {
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	return "", errors.New("exit status 1")
}

func testServiceEnv(t *testing.T, goos string, euid int) (serviceEnv, *recordRunner) {
	t.Helper()
	home := t.TempDir()
	r := &recordRunner{}
	vars := map[string]string{"REYA_BROWSER_HOME": filepath.Join(home, "data")}
	return serviceEnv{GOOS: goos, EUID: euid, User: "ada", Home: home, Exe: "/usr/local/bin/reya-browser",
		Getenv:  func(k string) string { return vars[k] },
		Environ: func() []string { return []string{"REYA_BROWSER_HOME=" + vars["REYA_BROWSER_HOME"]} },
		Run:     r,
		Dirs: func() (config.Dirs, error) {
			h := vars["REYA_BROWSER_HOME"]
			return config.Dirs{Data: h, Config: h, Cache: filepath.Join(h, "cache"), Run: filepath.Join(h, "run"), Logs: filepath.Join(h, "logs")}, nil
		},
		Running:   func(config.Dirs) bool { return false },
		LingerDir: t.TempDir(),
	}, r
}

func TestServiceUsage(t *testing.T) {
	env, r := testServiceEnv(t, "linux", 1000)
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "service install"},
		{[]string{"--help"}, 0, "holds no token or secret"},
		{[]string{"bogus"}, 2, "unknown command"},
		{[]string{"install", "extra"}, 2, "unexpected argument"},
	} {
		var out, errb bytes.Buffer
		if code := runService(c.args, env, &out, &errb); code != c.code || !strings.Contains(out.String()+errb.String(), c.want) {
			t.Errorf("%v: exit %d, output %q", c.args, code, out.String()+errb.String())
		}
	}
	if len(r.calls) > 0 {
		t.Fatalf("usage errors ran %q", r.calls)
	}
}

// A binary other accounts could replace is never registered to run at every login.
func TestServiceInstallRefusesBinaryOthersCanReplace(t *testing.T) {
	env, r := testServiceEnv(t, "linux", 1000)
	dir := t.TempDir()
	env.Exe = filepath.Join(dir, "reya-browser")
	if err := os.WriteFile(env.Exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = permtest.Chmod(dir, 0o700) })
	env.CheckBinary = selfupdate.CheckBinaryLocation
	var out, errb bytes.Buffer
	if code := runService([]string{"install"}, env, &out, &errb); code != 1 || !strings.Contains(errb.String(), "another account could replace") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
	if len(r.calls) > 0 {
		t.Fatalf("a refused install ran %q", r.calls)
	}
}

func TestServiceInstallRefusesRoot(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		env, r := testServiceEnv(t, goos, 0)
		var out, errb bytes.Buffer
		if code := runService([]string{"install"}, env, &out, &errb); code != 1 || !strings.Contains(errb.String(), "--allow-root") {
			t.Fatalf("%s: exit %d, %q", goos, code, errb.String())
		}
		if len(r.calls) > 0 {
			t.Fatalf("%s: root install ran %q", goos, r.calls)
		}
	}
}

// A temporary or versioned binary path is warned about, not refused.
func TestServiceInstallWarnsAboutPassingBinaries(t *testing.T) {
	unixJobsOnly(t)
	env, _ := testServiceEnv(t, "darwin", 501)
	env.Exe = "/private/var/folders/x/go-build123/b001/exe/reya-browser"
	var out, errb bytes.Buffer
	runService([]string{"install"}, env, &out, &errb)
	if !strings.Contains(errb.String(), "warning") || !strings.Contains(errb.String(), "go run") {
		t.Fatalf("no warning: %q", errb.String())
	}
	if _, err := os.Stat(filepath.Join(env.Home, "Library", "LaunchAgents", "ai.reya.browser.plist")); err != nil {
		t.Fatalf("the warning stopped the install: %v", err)
	}
	for exe, want := range map[string]string{
		"/opt/homebrew/Cellar/reya-browser/0.3.1/bin/reya-browser": "versioned",
		"/usr/local/bin/reya-browser":                              "",
		"/home/ada/v2/bin/reya-browser":                            "",
		"/tmp/x/reya-browser":                                      "temporary",
	} {
		if got := binaryWarning(exe, "/tmp"); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("binaryWarning(%q) = %q, want %q", exe, got, want)
		}
	}
}

// A symlink the user ran (a package manager's stable link) is kept rather than resolved.
func TestInvokedPathKeepsTheLink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "1.2.3", "reya-browser")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "reya-browser")
	if err := os.Symlink(real, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symbolic link needs Developer Mode or an elevated token on Windows")
		}
		t.Fatal(err)
	}
	if got := invokedPath(link, real); got != link {
		t.Errorf("invokedPath(link) = %q, want %q", got, link)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := invokedPath(other, real); got != real {
		t.Errorf("a different file was taken: %q", got)
	}
	if got := invokedPath("no-such-command-here", real); got != real {
		t.Errorf("an unknown command was taken: %q", got)
	}
}

func TestServiceStatusSaysBinaryIsGone(t *testing.T) {
	unixJobsOnly(t)
	env, _ := testServiceEnv(t, "darwin", 501)
	gone := filepath.Join(t.TempDir(), "gone", "reya-browser")
	plist := filepath.Join(env.Home, "Library", "LaunchAgents", "ai.reya.browser.plist")
	content, err := service.Plist(service.Spec{Exe: gone, Logs: "/l"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	runService([]string{"status"}, env, &out, &errb)
	if !strings.Contains(out.String(), gone) || !strings.Contains(out.String(), "no longer exists") {
		t.Fatalf("status: %q %q", out.String(), errb.String())
	}
}

func TestServiceInstallRefusesWhileStartedByHand(t *testing.T) {
	unixJobsOnly(t)
	env, _ := testServiceEnv(t, "darwin", 501)
	env.Running = func(config.Dirs) bool { return true }
	var out, errb bytes.Buffer
	if code := runService([]string{"install"}, env, &out, &errb); code != 1 || !strings.Contains(errb.String(), "reya-browser stop") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
}

func TestServiceInstallDarwinWritesPlist(t *testing.T) {
	unixJobsOnly(t)
	env, r := testServiceEnv(t, "darwin", 501)
	var out, errb bytes.Buffer
	// The fake fails every command, so the load fails after the plist is written.
	code := runService([]string{"install"}, env, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "login session") {
		t.Fatalf("exit %d, %q %q", code, out.String(), errb.String())
	}
	b, err := os.ReadFile(filepath.Join(env.Home, "Library", "LaunchAgents", "ai.reya.browser.plist"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<string>/usr/local/bin/reya-browser</string>", "<key>REYA_BROWSER_HOME</key>", "logs/daemon.log"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
	if len(r.calls) == 0 || !strings.HasPrefix(r.calls[len(r.calls)-1], "launchctl bootstrap gui/501 ") {
		t.Fatalf("calls %q", r.calls)
	}
}

func TestServiceStatusNotInstalled(t *testing.T) {
	unixJobsOnly(t)
	env, _ := testServiceEnv(t, "darwin", 501)
	var out, errb bytes.Buffer
	if code := runService([]string{"status", "--json"}, env, &out, &errb); code != 3 || !strings.Contains(out.String(), `"installed":false`) {
		t.Fatalf("exit %d, %q %q", code, out.String(), errb.String())
	}
	env, _ = testServiceEnv(t, "linux", 1000)
	out.Reset()
	errb.Reset()
	// systemctl --user does not answer: status says why.
	if code := runService([]string{"status"}, env, &out, &errb); code != 1 || !strings.Contains(errb.String(), "systemctl --user cannot reach") {
		t.Fatalf("exit %d, %q %q", code, out.String(), errb.String())
	}
}

// unixJobsOnly skips a test of the launchd or systemd job, whose Unix paths are not absolute on
// Windows; those run on macOS and Linux, and the Scheduled Task has tests of its own.
func unixJobsOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the launchd and systemd jobs take Unix paths")
	}
}

// On Windows the job is a Scheduled Task. A directory variable of the shell that is not stored
// for the account refuses the install (the task would not get it); a stored one goes through,
// and nothing but schtasks is asked.
func TestServiceInstallWindowsTask(t *testing.T) {
	env, r := testServiceEnv(t, "windows", -1)
	env.Exe = filepath.Join(t.TempDir(), "reya-browser.exe")
	env.UserID = "S-1-5-21-1-2-3-1001"
	stored := map[string]string{}
	env.Persistent = func(n string) (string, bool) { v, ok := stored[n]; return v, ok }
	var out, errb bytes.Buffer
	if code := runService([]string{"install"}, env, &out, &errb); code != 1 || !strings.Contains(errb.String(), "setx REYA_BROWSER_HOME") || len(r.calls) > 0 {
		t.Fatalf("unstored variable: exit %d, %q, calls %q", code, errb.String(), r.calls)
	}
	stored["REYA_BROWSER_HOME"] = env.Getenv("REYA_BROWSER_HOME")
	errb.Reset()
	// The fake fails every command, so registering the task fails after its record is written.
	code := runService([]string{"install"}, env, &out, &errb)
	dirs, _ := env.Dirs()
	b, err := os.ReadFile(filepath.Join(dirs.Data, "reya-browser-task.xml"))
	if code != 1 || err != nil || !strings.Contains(string(b), "<UserId>S-1-5-21-1-2-3-1001</UserId>") || strings.Contains(string(b), "REYA_BROWSER_HOME") {
		t.Fatalf("exit %d, %q, record %v %q", code, errb.String(), err, b)
	}
	for _, c := range r.calls {
		if !strings.HasPrefix(c, "schtasks ") && !strings.HasPrefix(c, "powershell.exe ") {
			t.Errorf("asked %q", c)
		}
	}
	if !strings.Contains(strings.Join(r.calls, "\n"), "schtasks /Create /TN "+service.TaskName(env.UserID)+" /XML ") {
		t.Errorf("calls %q", r.calls)
	}
}
