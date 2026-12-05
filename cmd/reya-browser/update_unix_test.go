//go:build darwin || linux

package main

import (
	"os/exec"
	"syscall"
	"testing"
)

// A process started in a session of its own, as `start` starts the daemon, leads it; one
// started like a command in a terminal does not.
func TestSessionLeader(t *testing.T) {
	for _, setsid := range []bool{true, false} {
		cmd := exec.Command("sleep", "5")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: setsid}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		got, err := sessionLeader(cmd.Process.Pid)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if err != nil || got != setsid {
			t.Errorf("setsid %v: leader %v, %v", setsid, got, err)
		}
	}
}
