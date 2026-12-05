package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

type binary = browser.Binary

func itoa(n int) string { return strconv.Itoa(n) }

// startSleeper starts a child process that just waits; the test kills it.
func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	path, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	cmd := exec.Command(path, "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// killPID kills a browser this test started.
func killPID(pid int) error {
	if pid <= 1 {
		return fmt.Errorf("bad pid %d", pid)
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}

// startOutsideBrowser starts a stand-in for a browser opened outside Reya Browser on dir,
// holding the browser's lock there. It is ended when the test ends.
func startOutsideBrowser(t *testing.T, dir string) int {
	t.Helper()
	pid := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+dir)
	host, _ := os.Hostname()
	if err := os.Symlink(fmt.Sprintf("%s-%d", host, pid), filepath.Join(dir, proc.LockFileName)); err != nil {
		t.Fatal(err)
	}
	return pid
}
