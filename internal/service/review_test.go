// The launchd and systemd job files take Unix paths, which are not absolute on Windows; these
// tests run on macOS and Linux. task_test.go covers the Scheduled Task on every system.

//go:build !windows

package service

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// scriptRunner records calls; a command listed in fail errors (once if once is set).
type scriptRunner struct {
	calls  []string
	out    map[string]string
	fail   map[string]bool
	failed map[string]bool
}

func (s *scriptRunner) Run(name string, args ...string) (string, error) {
	c := strings.Join(append([]string{name}, args...), " ")
	s.calls = append(s.calls, c)
	if s.fail[c] {
		return "boom", errors.New("exit status 1")
	}
	if v, ok := s.out[c]; ok {
		if v == "!" {
			return "", errors.New("exit status 1")
		}
		return v, nil
	}
	return "", nil
}

func (s *scriptRunner) has(c string) bool {
	for _, x := range s.calls {
		if x == c {
			return true
		}
	}
	return false
}

// A failed daemon-reload leaves the new unit on disk; the retry sees an unchanged file, skips
// the reload and the restart, and reports the stale running unit as current.
func TestReviewSystemdRetryAfterFailedReloadStaysStale(t *testing.T) {
	r := &scriptRunner{out: map[string]string{"systemctl --user is-active " + UnitName: "active"}, fail: map[string]bool{}}
	m := Manager{GOOS: "linux", UID: 1000, User: "ada", Dir: t.TempDir(), LingerDir: t.TempDir(), Run: r, Sleep: func(time.Duration) {}}
	if err := m.Install(Spec{Exe: "/opt/a/reya-browser", Logs: "/l"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	r.fail["systemctl --user daemon-reload"] = true
	if err := m.Install(Spec{Exe: "/opt/b/reya-browser", Logs: "/l"}, io.Discard); err == nil {
		t.Fatal("want the reload failure")
	}
	r.fail["systemctl --user daemon-reload"] = false
	r.calls = nil
	if err := m.Install(Spec{Exe: "/opt/b/reya-browser", Logs: "/l"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !r.has("systemctl --user daemon-reload") {
		t.Errorf("retry never reloads systemd, which still holds the old unit; calls: %q", r.calls)
	}
}

// bootout fails after the new plist was written; the retry finds the job loaded and the file
// unchanged, so it only kickstarts the old definition.
func TestReviewLaunchdRetryAfterFailedBootoutStaysStale(t *testing.T) {
	r := &scriptRunner{out: map[string]string{}, fail: map[string]bool{}}
	m := Manager{GOOS: "darwin", UID: 501, User: "ada", Dir: t.TempDir(), Run: r, Sleep: func(time.Duration) {}}
	// first install: not loaded (print fails), bootstrap works
	r.out["launchctl print gui/501/"+Label] = "!"
	if err := m.Install(Spec{Exe: "/opt/a/reya-browser", Logs: "/l"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	delete(r.out, "launchctl print gui/501/"+Label) // now loaded
	r.fail["launchctl bootout gui/501/"+Label] = true
	if err := m.Install(Spec{Exe: "/opt/b/reya-browser", Logs: "/l"}, io.Discard); err == nil {
		t.Fatal("want the bootout failure")
	}
	r.fail["launchctl bootout gui/501/"+Label] = false
	r.calls = nil
	if err := m.Install(Spec{Exe: "/opt/b/reya-browser", Logs: "/l"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !r.has("launchctl bootout gui/501/" + Label) {
		t.Errorf("retry never reloads the plist; the loaded job keeps the old one; calls: %q", r.calls)
	}
}
