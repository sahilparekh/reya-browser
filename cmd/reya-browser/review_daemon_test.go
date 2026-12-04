package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bystander starts an unrelated long-running process and returns it with a channel that is
// closed when it exits. It is killed when the test ends.
func bystander(t *testing.T) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Skipf("sleep: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = c.Process.Kill()
		<-done
	})
	return c, done
}

// A daemon that was killed leaves daemon.json behind, naming a pid that may now belong to any
// process of the user. A new daemon that holds the lock but has not replaced the file yet must
// not make `stop --force` trust it: nothing that is not proven to be the daemon is signalled.
func TestReviewStopForceSignalsAStalePid(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	paths := pathsFor(cfg, dirs)
	// The new daemon, still starting: it holds the lock and has not written its state yet.
	lock, held, _, err := acquireDaemonLock(paths.Lock)
	if err != nil || held {
		t.Fatalf("lock: %v %v", held, err)
	}
	defer lock.Unlock()
	// The killed daemon's state, whose pid now belongs to an unrelated process.
	other, otherDone := bystander(t)
	if err := writeState(paths.State, daemonState{PID: other.Process.Pid, Version: "old", Socket: paths.Socket, Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		code     int
		out, err string
	}
	res := make(chan result, 1)
	go func() {
		code, out, errb := cmd("stop", "--force", "--timeout", "300ms")
		res <- result{code, out, errb}
	}()
	select {
	case <-otherDone:
		t.Errorf("stop --force signalled pid %d, a process that is not the daemon", other.Process.Pid)
	case <-time.After(3 * time.Second):
	}
	lock.Unlock() // let stop finish
	select {
	case r := <-res:
		t.Logf("stop: %d %s %s", r.code, r.out, r.err)
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not return")
	}
}

// `start` gives up after --timeout and reports failure; the daemon it spawned must not keep
// running in the background and come up later.
func TestReviewStartTimeoutLeavesTheDaemonRunning(t *testing.T) {
	daemonHome(t)
	var pid int
	var done <-chan struct{}
	slow := func(*controller) (spawned, error) {
		c, d := bystander(t) // a daemon that does not answer in time
		pid, done = c.Process.Pid, d
		ch := make(chan error, 1)
		go func() { <-d; ch <- nil }()
		return spawned{exited: ch, stop: func(bool) { _ = c.Process.Kill() }}, nil
	}
	var out, errb bytes.Buffer
	if code := startWith([]string{"--timeout", "300ms"}, &out, &errb, slow); code != ctlExitFailed {
		t.Fatalf("start: %d %s %s", code, out.String(), errb.String())
	}
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Errorf("start reported failure but its daemon (pid %d) still runs", pid)
	}
}

// Two `start`s at once: both see no daemon and spawn one. The second daemon finds the lock taken
// and exits with "already running"; its `start` waits for the first and reports it running.
func TestReviewConcurrentStartsReportAFailure(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	paths := pathsFor(cfg, dirs)
	a, b := newInProc(t, nil), newInProc(t, nil)
	type result struct {
		code     int
		out, err string
	}
	run := func(spawn spawner) <-chan result {
		ch := make(chan result, 1)
		go func() {
			var out, errb bytes.Buffer
			code := startWith([]string{"--timeout", "20s"}, &out, &errb, spawn)
			ch <- result{code, out.String(), errb.String()}
		}()
		return ch
	}
	ra := run(a.spawn)
	// The second start spawns as soon as the first daemon holds the lock.
	rb := run(func(c *controller) (spawned, error) {
		deadline := time.Now().Add(10 * time.Second)
		for !held(paths) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return b.spawn(c)
	})
	for name, ch := range map[string]<-chan result{"first": ra, "second": rb} {
		select {
		case r := <-ch:
			if r.code != 0 {
				t.Errorf("%s start: %d %s %s", name, r.code, r.out, r.err)
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("%s start did not return", name)
		}
	}
	if code, out, errb := cmd("stop"); code != 0 {
		t.Errorf("stop: %d %s %s", code, out, errb)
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

// server.bind = "[::1]" passes validation and counts as loopback; the daemon must listen on it
// rather than join it with the port into "[[::1]]:port" and run without its TCP API.
func TestReviewBracketedIPv6BindHasNoTCPListener(t *testing.T) {
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	} else {
		l.Close()
	}
	_, cfg, dirs := daemonHome(t)
	cfg.Server.Bind = "[::1]"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the bind is refused up front, which is fine: %v", err)
	}
	paths := pathsFor(cfg, dirs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var errb syncBuffer
	go func() {
		done <- serveDaemon(ctx, daemonSetup{Config: cfg, Dirs: dirs, Log: slog.New(slog.DiscardHandler)}, &errb)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Error("the daemon did not stop")
		}
	}()
	// The daemon records itself as soon as it holds the lock, and its listeners once they serve.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if st, err := readState(paths.State); err == nil && st.HTTP != "" {
			break
		}
		select {
		case code := <-done:
			done <- code
			t.Fatalf("the daemon stopped (%d) without serving TCP for bind [::1]: %s", code, errb.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon serves no TCP listener for bind [::1]: %s", errb.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// daemon.json is private and holds no token; the log of a verbose daemon never holds one.
func TestReviewDaemonStateAndLogHoldNoToken(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	paths := pathsFor(cfg, dirs)
	p := newInProc(t, nil)
	var out, errb bytes.Buffer
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("start: %d %s %s", code, out.String(), errb.String())
	}
	if m := mode(t, paths.State); m.Perm() != 0o600 {
		t.Errorf("daemon.json mode %v", m)
	}
	state, _ := os.ReadFile(paths.State)
	agentTok, opTok := readToken(t, paths.AgentTokenFile), readToken(t, paths.OperatorTokenFile)
	code, sout, serr := cmd("status", "--json")
	if code != 0 {
		t.Errorf("status: %d %s %s", code, sout, serr)
	}
	if code, so, se := cmd("stop"); code != 0 {
		t.Fatalf("stop: %d %s %s", code, so, se)
	}
	all := string(state) + out.String() + errb.String() + sout + serr + p.logs.String() + p.stderr.String()
	for _, tok := range []string{agentTok, opTok} {
		if strings.Contains(all, tok) {
			t.Error("a token reached daemon.json, a command's output or the log")
		}
	}
}
