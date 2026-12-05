package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

// seedLocks creates Chrome's lock files in dir with the given SingletonLock target.
func seedLocks(t *testing.T, dir, target string) {
	t.Helper()
	for name, to := range map[string]string{
		LockFileName:   target,
		SocketFileName: "/nonexistent/scoped_dir/SingletonSocket",
		CookieFileName: "1234567890",
	} {
		if err := os.Symlink(to, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, VersionFileName), []byte("140.0.0.0"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lockFilesLeft(t *testing.T, dir string) []string {
	t.Helper()
	var left []string
	for _, n := range LockFiles {
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			left = append(left, n)
		}
	}
	return left
}

func hostname(t *testing.T) string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestClearStaleLockDeadPID is 01-LOCK-01: a lock naming this host and a dead pid is cleared,
// with every lock file removed.
func TestClearStaleLockDeadPID(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	seedLocks(t, dir, hostname(t)+"-"+strconv.Itoa(cmd.Process.Pid))

	res, err := ClearStaleLocks(dir, LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != LockCleared || res.Owner.PID != cmd.Process.Pid {
		t.Fatalf("got %+v", res)
	}
	if !slices.Equal(res.Removed, LockFiles) {
		t.Errorf("removed = %v, want %v", res.Removed, LockFiles)
	}
	if left := lockFilesLeft(t, dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// TestClearStaleLockLivePID is 01-LOCK-02: a lock held by a live process running with this
// user-data-dir is kept. A live pid whose argv lacks the dir (pid reuse) is stale and cleared.
func TestClearStaleLockLivePID(t *testing.T) {
	dir := t.TempDir()
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir})
	seedLocks(t, dir, hostname(t)+"-"+strconv.Itoa(fc.PID))

	res, err := ClearStaleLocks(dir, LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != LockHeld || len(res.Removed) != 0 {
		t.Fatalf("got %+v, want held", res)
	}
	if left := lockFilesLeft(t, dir); len(left) != len(LockFiles) {
		t.Fatalf("lock files touched: %v left", left)
	}

	// Same live pid, but a different profile: the lock in dir2 points at a process that does not
	// use dir2, so the pid was reused and the lock is stale.
	dir2 := t.TempDir()
	seedLocks(t, dir2, hostname(t)+"-"+strconv.Itoa(fc.PID))
	res, err = ClearStaleLocks(dir2, LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != LockCleared {
		t.Fatalf("reused pid: got %+v, want cleared", res)
	}
	if fc.Exited() {
		t.Fatal("lock cleanup affected the process")
	}
}

// TestClearStaleLockOtherHost is 01-LOCK-03: a lock naming another hostname is kept and reported
// as locked_by_other_host, unless the caller allows clearing it.
func TestClearStaleLockOtherHost(t *testing.T) {
	dir := t.TempDir()
	seedLocks(t, dir, "otherhost-1")
	res, err := ClearStaleLocks(dir, LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != LockedByOtherHost || res.Owner.Host != "otherhost" || res.Owner.PID != 1 {
		t.Fatalf("got %+v", res)
	}
	if left := lockFilesLeft(t, dir); len(left) != len(LockFiles) {
		t.Fatalf("lock files touched: %v left", left)
	}
	res, err = ClearStaleLocks(dir, LockOptions{AllowOtherHost: true})
	if err != nil || res.Status != LockCleared || len(lockFilesLeft(t, dir)) != 0 {
		t.Fatalf("AllowOtherHost: %+v %v", res, err)
	}
}

func TestClearStaleLocksAbsentAndMalformed(t *testing.T) {
	dir := t.TempDir()
	res, err := ClearStaleLocks(dir, LockOptions{})
	if err != nil || res.Status != LockAbsent || len(res.Removed) != 0 {
		t.Fatalf("empty dir: %+v %v", res, err)
	}
	// Companions without a lock are orphans.
	if err := os.Symlink("/nonexistent", filepath.Join(dir, SocketFileName)); err != nil {
		t.Fatal(err)
	}
	res, err = ClearStaleLocks(dir, LockOptions{})
	if err != nil || res.Status != LockAbsent || !slices.Equal(res.Removed, []string{SocketFileName}) {
		t.Fatalf("orphan socket: %+v %v", res, err)
	}
	seedLocks(t, dir, "no-pid-here")
	res, err = ClearStaleLocks(dir, LockOptions{})
	if err != nil || res.Status != LockCleared {
		t.Fatalf("malformed: %+v %v", res, err)
	}
}

func TestClearStaleLocksNeverFollowsSymlinks(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, CookieFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostname(t)+"-999999999", filepath.Join(dir, LockFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := ClearStaleLocks(dir, LockOptions{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("symlink target was touched: %q %v", b, err)
	}
}

func TestLockOwner(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := LockOwner(dir); ok || err != nil {
		t.Fatalf("absent: ok=%v err=%v", ok, err)
	}
	if err := os.Symlink("my-mac-host.local-4321", filepath.Join(dir, LockFileName)); err != nil {
		t.Fatal(err)
	}
	l, ok, err := LockOwner(dir)
	if !ok || err != nil || l.Host != "my-mac-host.local" || l.PID != 4321 {
		t.Fatalf("got %+v ok=%v err=%v", l, ok, err)
	}
}
