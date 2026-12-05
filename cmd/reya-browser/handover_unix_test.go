//go:build darwin || linux

package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadHostSecretsFromFD(t *testing.T) {
	for _, fd := range []int{0, 1, 2} {
		if _, err := readHostSecrets("", fd); err == nil {
			t.Errorf("fd %d accepted", fd)
		}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "s.json")
	if err := os.WriteFile(p, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A raw descriptor, owned by nothing else in this process, as a parent would pass it.
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readHostSecrets("", fd)
	if err != nil || string(b) != "[]" {
		t.Errorf("fd: %q %v", b, err)
	}
	// It was closed exactly once, by readHostSecrets.
	if err := syscall.Close(fd); err != syscall.EBADF {
		t.Errorf("the handed-over descriptor is still open (close = %v)", err)
	}
	// A number that is not open is refused, not adopted.
	if _, err := readHostSecrets("", fd); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Errorf("closed fd: %v", err)
	}
	// A descriptor of another kind (a directory here; the runtime's poller in a real run) is
	// refused and left open: this process does not own it.
	dfd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readHostSecrets("", dfd); err == nil || !strings.Contains(err.Error(), "not a pipe") {
		t.Errorf("directory fd: %v", err)
	}
	if err := syscall.Close(dfd); err != nil {
		t.Errorf("a refused descriptor was closed: %v", err)
	}
	// A pipe works, and only its read end is closed.
	var pfd [2]int
	if err := syscall.Pipe(pfd[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(pfd[1], []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Close(pfd[1]); err != nil {
		t.Fatal(err)
	}
	if b, err := readHostSecrets("", pfd[0]); err != nil || string(b) != "[]" {
		t.Errorf("pipe: %q %v", b, err)
	}
	if err := syscall.Close(pfd[0]); err != syscall.EBADF {
		t.Errorf("the pipe's read end is still open (close = %v)", err)
	}
	if _, err := readHostSecrets(t.TempDir(), -1); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("a directory: %v", err)
	}
}

// SIGTERM while serving ends the server cleanly (exit 0); the protocol stream holds only replies.
func TestRunMCPStopsOnSignal(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "off")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	var errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- runMCP(nil, inR, outW, &errb)
		outW.Close()
	}()
	go func() {
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n")
	}()
	sc := bufio.NewScanner(outR)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"id":1`) {
		t.Fatalf("no initialize reply: %q", sc.Text())
	}
	go func() {
		for sc.Scan() {
		}
	}()
	// The server is serving, so its signal handler is installed.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d: %s", code, errb.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("SIGTERM did not stop the server")
	}
}

// A secrets file that is a FIFO passes the permission check and then blocks the server's start-up
// forever in open().
func TestReviewSecretsFileFIFOBlocks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readHostSecrets(p, -1); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was accepted")
		}
	case <-time.After(2 * time.Second):
		t.Error("readHostSecrets blocks on a FIFO")
		// release the blocked open so the goroutine ends
		if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
	}
}

// Something holds a shared lock on daemon.lock for a moment (an older probe, or another tool). A
// daemon that starts in that moment retries its lock instead of saying another daemon runs.
func TestReviewDaemonRefusedByAStatusProbe(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	paths := pathsFor(cfg, dirs)
	f, err := os.OpenFile(paths.Lock, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// What lockHeld does in another process: a shared lock, released right away.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(5 * time.Millisecond)
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	defer func() { <-released }() // before the file is closed
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // stop as soon as it serves
	var errb syncBuffer
	code := serveDaemon(ctx, daemonSetup{Config: cfg, Dirs: dirs, Log: slog.New(slog.DiscardHandler)}, &errb)
	if code == daemonExitRunning {
		t.Errorf("no daemon runs, yet: %s", errb.String())
	}
}
