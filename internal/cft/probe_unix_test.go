//go:build unix

package cft

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A probe that times out takes its helpers with it.
func TestProbeTimeoutKillsProcessGroup(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	exe := filepath.Join(dir, "hang")
	os.WriteFile(exe, []byte("#!/bin/sh\nsleep 30 &\necho $! > "+pidFile+"\nwait\n"), 0o755)
	m, err := New(Options{Dir: dir + "/c", Platform: PlatformLinux64, ProbeTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.probeVersion(context.Background(), exe); err == nil {
		t.Fatal("hanging probe succeeded")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("helper %d outlived the probe", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The probe sees only a minimal environment and runs in the given directory.
func TestProbeEnvironmentAndDir(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	t.Setenv("REYA_PROBE_SECRET", "leak")
	dir := t.TempDir()
	exe := filepath.Join(dir, "env")
	os.WriteFile(exe, []byte("#!/bin/sh\nenv\npwd\necho 1.2.3.4\n"), 0o755)
	work := t.TempDir()
	m, err := New(Options{Dir: dir + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	out, err := m.probeVersionIn(context.Background(), exe, work)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "REYA_PROBE_SECRET") || strings.Contains(out, "HOME=") {
		t.Errorf("probe environment leaks: %s", out)
	}
	real, _ := filepath.EvalSymlinks(work)
	if !strings.Contains(out, real) && !strings.Contains(out, work) {
		t.Errorf("probe did not run in %s: %s", work, out)
	}
}
