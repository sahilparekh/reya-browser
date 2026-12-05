//go:build unix

package display

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
)

// spawnFake starts the fake Xvfb directly, the way a crashed process would have left one: in
// its own process group, with an instance directory and record under dir. It returns the record
// it wrote and the instance directory.
func spawnFake(t *testing.T, dir, sockDir string, mod func(*record)) (*record, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	sub, err := os.MkdirTemp(dir, "x-")
	if err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(sub, "Xauthority")
	cookie, _ := newCookie()
	if err := writeXauthority(auth, cookieEntries(cookie, "")); err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-displayfd", "3", "-screen", "0", "1920x1080x24", "-nolisten", "tcp", "-noreset", "-auth", auth)
	cmd.Env = append(os.Environ(), fakeEnv+"=1", fakeX11DirEnv+"="+sockDir, fakeLockDirEnv+"="+sockDir)
	cmd.ExtraFiles = []*os.File{pw}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		<-done
	})
	line, err := bufio.NewReader(pr).ReadString('\n')
	pr.Close()
	if err != nil {
		t.Fatal(err)
	}
	num, _ := strconv.Atoi(strings.TrimSpace(line))
	p, err := proc.Info(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	r := &record{Display: ":" + strconv.Itoa(num), Number: num, PID: cmd.Process.Pid, ProcStart: p.Start, Exe: exe, Auth: auth,
		Size: "1920x1080", Depth: 24, Shared: true, Sessions: []string{"old"},
		// The owner: this process's pid with another start time, that is a process that is gone.
		OwnerPID: os.Getpid(), OwnerStart: 1, StartedAt: time.Now()}
	if mod != nil {
		mod(r)
	}
	writeRecordFile(t, sub, r)
	return r, sub
}

func writeRecordFile(t *testing.T, sub string, r *record) {
	t.Helper()
	b, _ := json.Marshal(r)
	if err := os.WriteFile(filepath.Join(sub, recordFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newReapManager(t *testing.T, dir, sockDir string) *Manager {
	t.Helper()
	m, err := New(Options{Dir: dir, StopGrace: 300 * time.Millisecond,
		probe: probeEnv{goos: "linux", getenv: envOf(nil)}, x11Dir: sockDir, lockDir: sockDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

// A server whose owner is gone and that is verified to be the recorded one is ended, and its
// directory, socket and lock file are removed.
func TestReapVerifiedOrphan(t *testing.T) {
	dir, sock := filepath.Join(t.TempDir(), "display"), shortDir(t)
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	r, sub := spawnFake(t, dir, sock, nil)
	if !verifiedServer(r) {
		t.Fatalf("the fake is not verified: %+v", r)
	}
	if ownerAlive(r) {
		t.Fatal("the recorded owner counts as alive")
	}
	newReapManager(t, dir, sock)
	waitGone(t, r.PID)
	for _, p := range []string{sub, lockFile(sock, r.Number)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left", p)
		}
	}
}

// Nothing is signalled that cannot be verified: another start time, another executable, a
// process without the recorded Xauthority argument (here: this very test process). Their
// directories go; their lock files stay.
func TestReapNeverSignalsUnverified(t *testing.T) {
	dir, sock := filepath.Join(t.TempDir(), "display"), shortDir(t)
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	wrongStart, sub1 := spawnFake(t, dir, sock, func(r *record) { r.ProcStart++ })
	wrongExe, sub2 := spawnFake(t, dir, sock, func(r *record) { r.Exe = "/usr/bin/Xvfb" })
	noStart, sub3 := spawnFake(t, dir, sock, func(r *record) { r.ProcStart = 0 })
	me, _ := proc.Info(os.Getpid())
	exe, _ := os.Executable()
	selfRec := &record{Display: ":77", Number: 77, PID: os.Getpid(), ProcStart: me.Start, Exe: exe,
		Auth: "/nonexistent/Xauthority", OwnerPID: os.Getpid(), OwnerStart: 1}
	sub4, _ := os.MkdirTemp(dir, "x-")
	writeRecordFile(t, sub4, selfRec)
	if err := os.WriteFile(lockFile(sock, 77), []byte(strconv.Itoa(os.Getpid())), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*record{wrongStart, wrongExe, noStart, selfRec} {
		if verifiedServer(r) {
			t.Errorf("verified: %+v", r)
		}
	}
	newReapManager(t, dir, sock)
	time.Sleep(500 * time.Millisecond)
	for _, r := range []*record{wrongStart, wrongExe, noStart} {
		if !alive(r.PID) {
			t.Errorf("pid %d was signalled", r.PID)
		}
		if _, err := os.Lstat(lockFile(sock, r.Number)); err != nil {
			t.Errorf("the lock file of a running process was removed: %v", err)
		}
	}
	if _, err := os.Lstat(lockFile(sock, 77)); err != nil {
		t.Error("the lock file naming this live process was removed")
	}
	for _, s := range []string{sub1, sub2, sub3, sub4} {
		if _, err := os.Lstat(s); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left", s)
		}
	}
}

// Displays of a process that still runs are left alone; so is a fresh directory without a
// record (a start in progress), while an old one goes.
func TestReapKeepsLiveOwners(t *testing.T) {
	dir, sock := filepath.Join(t.TempDir(), "display"), shortDir(t)
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	me, _ := proc.Info(os.Getpid())
	r, sub := spawnFake(t, dir, sock, func(r *record) { r.OwnerStart = me.Start })
	fresh, _ := os.MkdirTemp(dir, "x-")
	old, _ := os.MkdirTemp(dir, "x-")
	past := time.Now().Add(-2 * orphanAge)
	os.Chtimes(old, past, past)
	newReapManager(t, dir, sock)
	if !alive(r.PID) {
		t.Error("a live owner's display was ended")
	}
	if _, err := os.Stat(sub); err != nil {
		t.Error("a live owner's directory was removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh directory was removed")
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Error("an old directory without a record was kept")
	}
	// It is listed as live.
	st, err := ReadStatus(dir)
	if err != nil || len(st) != 1 || st[0].PID != r.PID || st[0].Display != r.Display {
		t.Errorf("status %+v %v", st, err)
	}
}

// A dead server's record is cleaned up; its lock file goes only when it names that server.
func TestReapDeadServer(t *testing.T) {
	dir, sock := filepath.Join(t.TempDir(), "display"), shortDir(t)
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	r, sub := spawnFake(t, dir, sock, nil)
	if err := syscall.Kill(r.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGone(t, r.PID)
	if _, err := os.Lstat(lockFile(sock, r.Number)); err != nil {
		t.Fatal("the killed fake left no lock file to test with")
	}
	if st, _ := ReadStatus(dir); len(st) != 0 {
		t.Errorf("a dead display is listed: %+v", st)
	}
	newReapManager(t, dir, sock)
	for _, p := range []string{sub, lockFile(sock, r.Number), filepath.Join(sock, "X"+strconv.Itoa(r.Number))} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left", p)
		}
	}
}

func TestEnsureDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "run", "display")
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("made %v %v", fi, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("a looser mode was kept: %v", fi.Mode())
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(link); err == nil {
		t.Error("a symbolic link was accepted")
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(file); err == nil {
		t.Error("a file was accepted")
	}
}
