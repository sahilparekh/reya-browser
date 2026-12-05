// The launchd and systemd job files take Unix paths, which are not absolute on Windows; these
// tests run on macOS and Linux. task_test.go covers the Scheduled Task on every system.

//go:build !windows

package service

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// golden compares got with testdata/name, or rewrites it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs from the golden file:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

var plainSpec = Spec{Exe: "/usr/local/bin/reya-browser", Logs: "/home/ada/.local/share/reya-browser/logs"}

// oddSpec has every character the formats must escape.
var oddSpec = Spec{
	Exe:  `/Users/ada/My Tools/r&d <x> 100%/$HOME/reya-browser`,
	Logs: `/Users/ada/Library/Logs/re"ya" 5% $x\`,
	Env:  []string{"REYA_BROWSER_HOME=/Users/ada/Reya Data/50% & more", `XDG_DATA_HOME=/srv/"d"$x`},
}

func TestPlistGolden(t *testing.T) {
	for name, s := range map[string]Spec{"plain.plist": plainSpec, "escaped.plist": oddSpec} {
		got, err := Plist(s)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name, got)
	}
}

func TestUnitGolden(t *testing.T) {
	for name, s := range map[string]Spec{"plain.service": plainSpec, "escaped.service": oddSpec} {
		got, err := Unit(s)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name, got)
	}
}

func TestPlistIsWellFormed(t *testing.T) {
	if _, err := exec.LookPath("plutil"); err != nil {
		t.Skip("plutil is macOS only")
	}
	got, _ := Plist(oddSpec)
	p := filepath.Join(t.TempDir(), "x.plist")
	if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("plutil", "-lint", p).CombinedOutput(); err != nil {
		t.Fatalf("plutil: %v: %s", err, out)
	}
}

func TestSpecRefusesBadInput(t *testing.T) {
	for _, s := range []Spec{
		{Exe: "reya-browser", Logs: "/l"},
		{Exe: "/bin/x", Logs: "logs"},
		{Exe: "/bin/x\nExecStartPre=/bin/evil", Logs: "/l"},
		{Exe: "/bin/x", Logs: "/l", Env: []string{"A=1\n[Service]"}},
		{Exe: "/bin/x", Logs: "/l", Env: []string{"novalue"}},
	} {
		if _, err := Unit(s); err == nil {
			t.Errorf("Unit(%q) accepted", s)
		}
		if _, err := Plist(s); err == nil {
			t.Errorf("Plist(%q) accepted", s)
		}
	}
	// systemd cannot run these at all; launchd can.
	for _, exe := range []string{`/opt/a"b/reya-browser`, `/opt/a\b/reya-browser`} {
		s := Spec{Exe: exe, Logs: "/l"}
		if _, err := Unit(s); err == nil {
			t.Errorf("Unit accepted %q", exe)
		}
		if _, err := Plist(s); err != nil {
			t.Errorf("Plist(%q): %v", exe, err)
		}
	}
}

func TestSpecEnvKeepsDirectoriesOnly(t *testing.T) {
	vals := map[string]string{
		"REYA_BROWSER_HOME":      "/data/rb/",
		"XDG_DATA_HOME":          "relative/path",
		"XDG_CONFIG_HOME":        "/home/ada/.config",
		"REYA_BROWSER_API_TOKEN": "secret-value-never-copied",
		"REYA_BROWSER_VAULT_KEY": "secret-value-never-copied",
	}
	got := SpecEnv(func(k string) string { return vals[k] })
	want := []string{"REYA_BROWSER_HOME=/data/rb", "XDG_CONFIG_HOME=/home/ada/.config"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("SpecEnv = %q, want %q", got, want)
	}
	for _, f := range []func(Spec) (string, error){Plist, Unit} {
		out, _ := f(Spec{Exe: "/bin/x", Logs: "/l", Env: got})
		if strings.Contains(out, "secret-value") || strings.Contains(out, "TOKEN") {
			t.Fatalf("a secret reached the job file:\n%s", out)
		}
	}
}

// fakeRunner answers commands from a table and records them.
type fakeRunner struct {
	calls   []string
	answers map[string]fakeAnswer
	// fails counts down failures of a command before it succeeds.
	fails map[string]int
}

type fakeAnswer struct {
	out string
	err error
}

func (f *fakeRunner) Run(name string, args ...string) (string, error) {
	c := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, c)
	if f.fails[c] > 0 {
		f.fails[c]--
		return "Bootstrap failed: 5: Input/output error", errors.New("exit status 5")
	}
	a := f.answers[c]
	return a.out, a.err
}

func (f *fakeRunner) called(c string) bool {
	for _, x := range f.calls {
		if x == c {
			return true
		}
	}
	return false
}

var errExit = errors.New("exit status 1")

func newManager(t *testing.T, goos string, r *fakeRunner) Manager {
	t.Helper()
	return Manager{GOOS: goos, UID: 501, User: "ada", Dir: t.TempDir(), LingerDir: t.TempDir(), Run: r,
		Sleep: func(time.Duration) {}}
}

func TestLaunchdInstallIsIdempotent(t *testing.T) {
	r := &fakeRunner{answers: map[string]fakeAnswer{
		"launchctl print gui/501/ai.reya.browser": {err: errExit},
	}, fails: map[string]int{}}
	m := newManager(t, "darwin", r)
	var out bytes.Buffer
	if err := m.Install(plainSpec, &out); err != nil {
		t.Fatal(err)
	}
	if !r.called("launchctl bootstrap gui/501 " + m.Path()) {
		t.Fatalf("not bootstrapped: %q", r.calls)
	}
	fi, err := os.Stat(m.Path())
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("plist: %v %v", fi, err)
	}

	// Loaded and unchanged: only a kickstart, no unload.
	r.calls = nil
	r.answers["launchctl print gui/501/ai.reya.browser"] = fakeAnswer{out: "state = running"}
	if err := m.Install(plainSpec, &out); err != nil {
		t.Fatal(err)
	}
	if r.called("launchctl bootout gui/501/ai.reya.browser") || !r.called("launchctl kickstart gui/501/ai.reya.browser") {
		t.Fatalf("second install: %q", r.calls)
	}

	// Changed while loaded: unload, then load again, retrying while bootout finishes.
	r.calls = nil
	other := plainSpec
	other.Exe = "/opt/reya-browser"
	r.fails["launchctl bootstrap gui/501 "+m.Path()] = 2
	if err := m.Install(other, &out); err != nil {
		t.Fatal(err)
	}
	if !r.called("launchctl bootout gui/501/ai.reya.browser") {
		t.Fatalf("changed install did not unload: %q", r.calls)
	}
	if n := strings.Count(strings.Join(r.calls, "\n"), "launchctl bootstrap"); n != 3 {
		t.Fatalf("bootstrap tried %d times, want 3", n)
	}
}

func TestLaunchdInstallWithoutGUISession(t *testing.T) {
	r := &fakeRunner{answers: map[string]fakeAnswer{
		"launchctl print gui/501/ai.reya.browser": {err: errExit},
	}, fails: map[string]int{}}
	m := newManager(t, "darwin", r)
	r.fails["launchctl bootstrap gui/501 "+m.Path()] = 100
	err := m.Install(plainSpec, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "login session") {
		t.Fatalf("err = %v", err)
	}
}

func TestLaunchdUninstall(t *testing.T) {
	r := &fakeRunner{answers: map[string]fakeAnswer{}, fails: map[string]int{}}
	m := newManager(t, "darwin", r)
	if err := os.WriteFile(m.Path(), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := m.Uninstall(&out); err != nil {
		t.Fatal(err)
	}
	if !r.called("launchctl bootout gui/501/ai.reya.browser") {
		t.Fatalf("calls %q", r.calls)
	}
	if _, err := os.Stat(m.Path()); !os.IsNotExist(err) {
		t.Fatal("plist left behind")
	}
	// Again: nothing to do.
	r.answers["launchctl print gui/501/ai.reya.browser"] = fakeAnswer{err: errExit}
	out.Reset()
	if err := m.Uninstall(&out); err != nil || !strings.Contains(out.String(), "not installed") {
		t.Fatalf("second uninstall: %v %q", err, out.String())
	}
}

func TestLaunchdStatus(t *testing.T) {
	r := &fakeRunner{answers: map[string]fakeAnswer{
		"launchctl print gui/501/ai.reya.browser": {out: "gui/501/ai.reya.browser = {\n\tstate = running\n\tpid = 4242\n\tendpoints = {\n\t\tstate = active\n\t}\n}"},
	}}
	m := newManager(t, "darwin", r)
	content, _ := Plist(plainSpec)
	if err := os.WriteFile(m.Path(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(plainSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Installed || !st.Current || !st.Loaded || !st.Running || st.Detail != "state running, pid 4242" {
		t.Fatalf("status %+v", st)
	}
	st, _ = m.Status(Spec{Exe: "/elsewhere", Logs: plainSpec.Logs})
	if st.Current {
		t.Fatal("a plist for another binary counted as current")
	}
}

func systemdRunner(active string) *fakeRunner {
	return &fakeRunner{answers: map[string]fakeAnswer{
		"systemctl --user is-active reya-browser.service":  {out: active},
		"systemctl --user is-enabled reya-browser.service": {out: "enabled"},
	}, fails: map[string]int{}}
}

func TestSystemdInstallIsIdempotent(t *testing.T) {
	r := systemdRunner("inactive")
	m := newManager(t, "linux", r)
	var out bytes.Buffer
	if err := m.Install(plainSpec, &out); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl --user show-environment",
		"systemctl --user daemon-reload",
		"systemctl --user enable reya-browser.service",
		"systemctl --user is-active reya-browser.service",
		"systemctl --user start reya-browser.service",
	}
	if strings.Join(r.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(r.calls, "\n"))
	}
	if !strings.Contains(out.String(), "loginctl enable-linger ada") {
		t.Fatalf("no linger hint: %q", out.String())
	}

	// Unchanged and running: systemd is reloaded (always), but nothing is restarted.
	r.calls = nil
	r.answers["systemctl --user is-active reya-browser.service"] = fakeAnswer{out: "active"}
	if err := os.WriteFile(filepath.Join(m.LingerDir, "ada"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := m.Install(plainSpec, &out); err != nil {
		t.Fatal(err)
	}
	if r.called("systemctl --user restart reya-browser.service") || r.called("systemctl --user start reya-browser.service") {
		t.Fatalf("second install: %q", r.calls)
	}
	if strings.Contains(out.String(), "enable-linger") {
		t.Fatalf("linger hint with lingering on: %q", out.String())
	}

	// Changed while running: reload and restart.
	r.calls = nil
	if err := m.Install(Spec{Exe: "/opt/reya-browser", Logs: plainSpec.Logs}, &out); err != nil {
		t.Fatal(err)
	}
	if !r.called("systemctl --user daemon-reload") || !r.called("systemctl --user restart reya-browser.service") {
		t.Fatalf("changed install: %q", r.calls)
	}
}

func TestSystemdUnreachable(t *testing.T) {
	r := systemdRunner("")
	r.answers["systemctl --user show-environment"] = fakeAnswer{out: "Failed to connect to bus: No medium found", err: errExit}
	m := newManager(t, "linux", r)
	err := m.Install(plainSpec, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "loginctl enable-linger ada") || !strings.Contains(err.Error(), "No medium found") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(m.Path()); !os.IsNotExist(err) {
		t.Fatal("unit written although systemd is unreachable")
	}

	r.answers["systemctl --user show-environment"] = fakeAnswer{err: exec.ErrNotFound}
	if err := m.Install(plainSpec, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "systemctl is not installed") {
		t.Fatalf("err = %v", err)
	}
}

func TestSystemdUninstall(t *testing.T) {
	r := systemdRunner("active")
	m := newManager(t, "linux", r)
	if err := m.Install(plainSpec, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	var out bytes.Buffer
	if err := m.Uninstall(&out); err != nil {
		t.Fatal(err)
	}
	if !r.called("systemctl --user disable --now reya-browser.service") || !r.called("systemctl --user daemon-reload") {
		t.Fatalf("calls %q", r.calls)
	}
	if _, err := os.Stat(m.Path()); !os.IsNotExist(err) {
		t.Fatal("unit left behind")
	}
	r.calls = nil
	out.Reset()
	if err := m.Uninstall(&out); err != nil || !strings.Contains(out.String(), "not installed") || r.called("systemctl --user disable --now reya-browser.service") {
		t.Fatalf("second uninstall: %v %q %q", err, out.String(), r.calls)
	}
}

func TestSystemdStatus(t *testing.T) {
	r := systemdRunner("failed")
	m := newManager(t, "linux", r)
	content, _ := Unit(plainSpec)
	if err := os.WriteFile(m.Path(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(plainSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Installed || !st.Current || !st.Loaded || st.Running || st.Linger || st.Detail != "enabled: enabled, active: failed" {
		t.Fatalf("status %+v", st)
	}
}

// A failed install leaves its marker; a later uninstall removes it with the job file.
func TestPendingMarkerLifecycle(t *testing.T) {
	r := systemdRunner("active")
	r.answers["systemctl --user daemon-reload"] = fakeAnswer{err: errExit}
	m := newManager(t, "linux", r)
	if err := m.Install(plainSpec, &bytes.Buffer{}); err == nil {
		t.Fatal("want the reload failure")
	}
	if _, err := os.Stat(m.pendingPath()); err != nil {
		t.Fatalf("no marker after a failed install: %v", err)
	}
	delete(r.answers, "systemctl --user daemon-reload")
	r.calls = nil
	if err := m.Install(plainSpec, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !r.called("systemctl --user restart reya-browser.service") {
		t.Fatalf("the retry did not restart the stale unit: %q", r.calls)
	}
	if _, err := os.Stat(m.pendingPath()); !os.IsNotExist(err) {
		t.Fatal("marker left after a good install")
	}
}

func TestInstalledExeRoundTrips(t *testing.T) {
	for _, s := range []Spec{plainSpec, oddSpec} {
		p, _ := Plist(s)
		u, _ := Unit(s)
		if got := installedExe("darwin", p); got != s.Exe {
			t.Errorf("plist: %q, want %q", got, s.Exe)
		}
		if got := installedExe("linux", u); got != s.Exe {
			t.Errorf("unit: %q, want %q", got, s.Exe)
		}
	}
}
