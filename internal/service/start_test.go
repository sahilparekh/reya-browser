// The launchd and systemd job files take Unix paths, which are not absolute on Windows; these
// tests run on macOS and Linux. task_test.go covers the Scheduled Task on every system.

//go:build !windows

package service

import "testing"

// Start starts a stopped job without restarting a running one.
func TestStartAsksTheServiceManager(t *testing.T) {
	r := &fakeRunner{}
	m := Manager{GOOS: "darwin", UID: 501, Run: r, Dir: t.TempDir()}
	if err := m.Start(); err != nil || !r.called("launchctl kickstart gui/501/"+Label) {
		t.Errorf("darwin: %v %v", err, r.calls)
	}
	r = &fakeRunner{}
	m = Manager{GOOS: "linux", UID: 1000, User: "ada", Run: r, Dir: t.TempDir()}
	if err := m.Start(); err != nil || !r.called("systemctl --user start "+UnitName) {
		t.Errorf("linux: %v %v", err, r.calls)
	}
	r = &fakeRunner{answers: map[string]fakeAnswer{"systemctl --user show-environment": {err: errExit}}}
	m.Run = r
	if err := m.Start(); err == nil || r.called("systemctl --user start "+UnitName) {
		t.Errorf("linux without a user manager: %v %v", err, r.calls)
	}
	if err := (Manager{GOOS: "plan9", Run: r}).Start(); err == nil {
		t.Error("plan9 accepted")
	}
}
