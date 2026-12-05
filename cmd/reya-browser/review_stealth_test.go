//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A terminal that is closed sends SIGHUP. doctor --stealth must clean up on it as it does on
// SIGINT and SIGTERM: no temporary directory (profile and work files) may stay behind.
func TestReviewDoctorStealthSighupLeavesNoTempDir(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rb")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	tmp := t.TempDir()
	cmd := exec.Command(bin, "doctor", "--stealth", "--timeout", "2m")
	cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() { _ = cmd.Process.Kill() }()

	glob := filepath.Join(tmp, "reya-doctor-stealth-*")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if m, _ := filepath.Glob(glob); len(m) > 0 {
			break
		}
		select {
		case <-done:
			t.Skip("the command ended before making its temporary directory (no browser here)")
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Skip("no temporary directory appeared")
		}
	}
	time.Sleep(time.Second)
	_ = cmd.Process.Signal(syscall.SIGHUP)
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the command did not end after SIGHUP")
	}
	time.Sleep(time.Second)
	if m, _ := filepath.Glob(glob); len(m) > 0 {
		t.Errorf("temporary directory left behind after SIGHUP: %v", m)
	}
}
