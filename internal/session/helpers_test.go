package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// startOutsideBrowser starts a stand-in for a browser opened outside Reya Browser on dir,
// holding the browser's lock there. It is ended when the test ends.
func startOutsideBrowser(t *testing.T, dir string) int {
	t.Helper()
	pid := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+dir)
	if runtime.GOOS == "windows" {
		// Chrome on Windows holds its lockfile open; this process holds it for the stand-in.
		f, err := os.Create(filepath.Join(dir, proc.WindowsLockFileName))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return pid
	}
	host, _ := os.Hostname()
	if err := os.Symlink(fmt.Sprintf("%s-%d", host, pid), filepath.Join(dir, proc.LockFileName)); err != nil {
		t.Fatal(err)
	}
	return pid
}
