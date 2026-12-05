//go:build linux

package display

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// startParent runs the test binary as a process that owns a virtual display (see displayParent)
// and returns its command and the server's pid and display number.
func startParent(t *testing.T, env ...string) (*exec.Cmd, int, int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("the parent said nothing: %v", err)
	}
	var pid, num int
	if _, err := fmt.Sscanf(line, "%d %d", &pid, &num); err != nil {
		t.Fatalf("the parent said %q", line)
	}
	return cmd, pid, num
}

// When the process that started a virtual display dies without stopping it, the kernel ends the
// server (SIGTERM, so it removes its own socket and lock file): no Xvfb is left behind.
func TestServerEndsWithItsParent(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		sock := shortDir(t)
		cmd, pid, num := startParent(t, parentEnv+"="+filepath.Join(t.TempDir(), "display"), parentFakeEnv+"="+sock)
		if !alive(pid) {
			t.Fatal("the server is not running")
		}
		_ = cmd.Process.Signal(syscall.SIGKILL)
		_ = cmd.Wait()
		waitGone(t, pid)
		if _, err := os.Lstat(lockFile(sock, num)); !errors.Is(err, os.ErrNotExist) {
			t.Error("the server did not end cleanly on its parent's death (lock file left)")
		}
	})
	t.Run("real", func(t *testing.T) {
		requireXvfb(t)
		cmd, pid, num := startParent(t, parentEnv+"="+filepath.Join(t.TempDir(), "display"))
		if !alive(pid) {
			t.Fatal("the server is not running")
		}
		_ = cmd.Process.Signal(syscall.SIGKILL)
		_ = cmd.Wait()
		deadline := time.Now().Add(10 * time.Second)
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if alive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("Xvfb outlived its parent")
		}
		if _, err := os.Lstat(lockFile("/tmp", num)); !errors.Is(err, os.ErrNotExist) {
			t.Error("Xvfb left its lock file")
		}
	})
}
