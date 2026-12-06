package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// daemonChildEnv makes the test binary act as reya-browser, so `start` can spawn it as the
// daemon process.
const daemonChildEnv = "REYA_BROWSER_TEST_DAEMON_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(daemonChildEnv) == "1" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// daemonHome points every command at a fresh private home under /tmp (socket paths have a
// length limit) with a free TCP port, and returns its config and directories.
func daemonHome(t *testing.T) (string, config.Config, config.Dirs) {
	t.Helper()
	root := "/tmp"
	if goruntime.GOOS == "windows" {
		root = "" // the temp folder: socket paths there stay within Windows' 108 bytes
	}
	home, err := os.MkdirTemp(root, "rbd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := permtest.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REYA_BROWSER_HOME", home)
	t.Setenv("REYA_BROWSER_SERVER_PORT", "0")
	t.Setenv("REYA_BROWSER_API_TOKEN", "")
	t.Setenv("REYA_BROWSER_OPERATOR_TOKEN", "")
	loaded, err := config.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := config.ResolveDirs()
	if err != nil {
		t.Fatal(err)
	}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	return home, loaded.Config, dirs
}

// reloadHome loads the config again after a test changed the environment.
func reloadHome(t *testing.T) (string, config.Config, config.Dirs) {
	t.Helper()
	loaded, err := config.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := config.ResolveDirs()
	if err != nil {
		t.Fatal(err)
	}
	return os.Getenv("REYA_BROWSER_HOME"), loaded.Config, dirs
}

// inProc runs daemons in this process, for `start` to spawn.
type inProc struct {
	t      *testing.T
	logs   *syncBuffer
	stderr *syncBuffer
	setup  func(*daemonSetup)
	runs   []*inProcRun
}

type inProcRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	code   int
}

func newInProc(t *testing.T, setup func(*daemonSetup)) *inProc {
	return &inProc{t: t, logs: &syncBuffer{}, stderr: &syncBuffer{}, setup: setup}
}

// inProcExit is an in-process daemon's exit, with its code as a process would report it.
type inProcExit int

func (e inProcExit) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e inProcExit) ExitCode() int { return int(e) }

func (p *inProc) spawn(c *controller) (spawned, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := daemonSetup{Config: c.cfg, Dirs: c.dirs,
		Log: slog.New(slog.NewTextHandler(p.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	if p.setup != nil {
		p.setup(&s)
	}
	r := &inProcRun{cancel: cancel, done: make(chan struct{})}
	p.runs = append(p.runs, r)
	exited := make(chan error, 1)
	go func() {
		r.code = serveDaemon(ctx, s, p.stderr)
		close(r.done)
		if r.code != 0 {
			exited <- inProcExit(r.code)
		} else {
			exited <- nil
		}
	}()
	p.t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(90 * time.Second):
			p.t.Error("an in-process daemon did not stop")
		}
	})
	return spawned{exited: exited, stop: func(bool) { cancel() }}, nil
}

// held reports whether a daemon holds the directory's lock.
func held(paths daemonPaths) bool {
	_, ok := lockHolder(paths.Lock)
	return ok
}

// last waits for the latest daemon to return and gives its exit code.
func (p *inProc) last(d time.Duration) (int, bool) {
	r := p.runs[len(p.runs)-1]
	select {
	case <-r.done:
		return r.code, true
	case <-time.After(d):
		return 0, false
	}
}

// cmd runs a command and returns its exit code and both outputs.
func cmd(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	// The permission bits through permtest: on Windows they stand for the access list.
	return fi.Mode().Type() | permtest.LPerm(t, path)
}

func readToken(t *testing.T, path string) string {
	t.Helper()
	tok, err := httpapi.ReadTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// healthOver asks a daemon's TCP listener for its health with a token.
func healthOver(t *testing.T, addr, token string) int {
	t.Helper()
	hr, _ := http.NewRequest("GET", "http://"+addr+"/v1/health", nil)
	if token != "" {
		hr.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestServiceCommandsWhenNothingRuns(t *testing.T) {
	daemonHome(t)
	if code, out, _ := cmd("status"); code != ctlExitNotRunning || !strings.Contains(out, "not running") {
		t.Errorf("status: %d %q", code, out)
	}
	if code, out, _ := cmd("status", "--json"); code != ctlExitNotRunning || !strings.Contains(out, `"running":false`) {
		t.Errorf("status --json: %d %q", code, out)
	}
	if code, out, _ := cmd("stop"); code != 0 || !strings.Contains(out, "not running") {
		t.Errorf("stop: %d %q", code, out)
	}
}

// A daemon refuses to listen beyond this machine unless the config allows it explicitly, and
// refuses a named token file that does not exist.
func TestDaemonRefusesUnsafeConfig(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	for _, c := range []struct {
		mut  func(*config.Config)
		want string
	}{
		{func(c *config.Config) { c.Server.Bind = "0.0.0.0"; c.Server.APIToken = "agent-token-value-0123456789" }, "allow_remote"},
		{func(c *config.Config) { c.Server.Bind = "0.0.0.0"; c.Server.AllowRemote = true }, "explicitly"},
		{func(c *config.Config) { c.Server.APITokenFile = filepath.Join(dirs.Data, "missing") }, "does not exist"},
	} {
		cc := cfg
		c.mut(&cc)
		var errb syncBuffer
		code := serveDaemon(context.Background(), daemonSetup{Config: cc, Dirs: dirs, Log: slog.New(slog.DiscardHandler)}, &errb)
		if code != daemonExitFailed || !strings.Contains(errb.String(), c.want) {
			t.Errorf("%d %q (want %q)", code, errb.String(), c.want)
		}
	}
	if held(pathsFor(cfg, dirs)) {
		t.Error("a refused daemon kept the lock")
	}
}

// start, status, a second daemon, stop and a restart, with the daemon in this process.
func TestDaemonLifecycle(t *testing.T) {
	home, cfg, dirs := daemonHome(t)
	p := newInProc(t, nil)
	paths := pathsFor(cfg, dirs)
	var outputs bytes.Buffer
	record := func(parts ...string) {
		for _, s := range parts {
			outputs.WriteString(s)
		}
	}

	var out, errb bytes.Buffer
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("start: %d\n%s\n%s", code, out.String(), errb.String())
	}
	record(out.String(), errb.String())
	for _, want := range []string{"is running (pid", paths.Socket, "http://127.0.0.1:", paths.AgentTokenFile, paths.OperatorTokenFile, paths.Log} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("start does not say %q:\n%s", want, out.String())
		}
	}
	agentTok, opTok := readToken(t, paths.AgentTokenFile), readToken(t, paths.OperatorTokenFile)
	if agentTok == opTok || len(agentTok) < 32 {
		t.Error("the generated tokens are weak or equal")
	}
	for path, want := range map[string]os.FileMode{paths.AgentTokenFile: 0o600, paths.OperatorTokenFile: 0o600,
		paths.Socket: os.ModeSocket | 0o600, dirs.Run: os.ModeDir | 0o700, home: os.ModeDir | 0o700} {
		if got := mode(t, path); got != want {
			t.Errorf("%s: mode %v, want %v", path, got, want)
		}
	}
	st, err := readState(paths.State)
	if err != nil || st.PID != os.Getpid() || st.Socket != paths.Socket || st.HTTP == "" {
		t.Fatalf("state: %+v %v", st, err)
	}

	code, sout, serr := cmd("status")
	record(sout, serr)
	if code != 0 || !strings.Contains(sout, "sessions        0") || !strings.Contains(sout, "uptime") {
		t.Errorf("status: %d %s %s", code, sout, serr)
	}
	code, sout, _ = cmd("status", "--json")
	record(sout)
	var rep struct {
		Running, Answering bool
		Health             health
	}
	if code != 0 || json.Unmarshal([]byte(sout), &rep) != nil || !rep.Answering || rep.Health.PID != os.Getpid() || len(rep.Health.Listeners) != 2 {
		t.Errorf("status --json: %d %s", code, sout)
	}

	// Health is token-protected on TCP.
	if st := healthOver(t, st.HTTP, ""); st != 401 {
		t.Errorf("health without a token: %d", st)
	}
	if st := healthOver(t, st.HTTP, agentTok); st != 200 {
		t.Errorf("health with the agent token: %d", st)
	}

	// A second daemon on the same directory is refused, and leaves the first alone.
	var second syncBuffer
	if code := serveDaemon(context.Background(), daemonSetup{Config: cfg, Dirs: dirs, Log: slog.New(slog.DiscardHandler)}, &second); code != daemonExitRunning ||
		!strings.Contains(second.String(), "already running") {
		t.Errorf("second daemon: %d %q", code, second.String())
	}
	// The LaunchAgent's flag turns that refusal into exit 0, so launchd does not restart it.
	var okOut, okErr bytes.Buffer
	if code := run([]string{"daemon", "--exit-ok-if-running"}, &okOut, &okErr); code != 0 || !strings.Contains(okErr.String(), "already running") {
		t.Errorf("second daemon with --exit-ok-if-running: %d %q", code, okErr.String())
	}
	out.Reset()
	errb.Reset()
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 || !strings.Contains(out.String(), "already running") || len(p.runs) != 1 {
		t.Errorf("start while running: %d %s %s", code, out.String(), errb.String())
	}
	record(out.String(), errb.String())

	code, sout, serr = cmd("stop")
	record(sout, serr)
	if code != 0 || !strings.Contains(sout, "stopped") {
		t.Fatalf("stop: %d %s %s", code, sout, serr)
	}
	if code, ok := p.last(30 * time.Second); !ok || code != 0 {
		t.Fatalf("the daemon did not return cleanly: %d %v", code, ok)
	}
	for _, gone := range []string{paths.Socket, paths.State} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is left after stop", gone)
		}
	}
	if held(paths) {
		t.Error("the lock is held after stop")
	}
	if code, sout, _ := cmd("status"); code != ctlExitNotRunning {
		t.Errorf("status after stop: %d %s", code, sout)
	}

	// A restart reuses the tokens.
	out.Reset()
	errb.Reset()
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("restart: %d %s %s", code, out.String(), errb.String())
	}
	record(out.String(), errb.String())
	if readToken(t, paths.AgentTokenFile) != agentTok || readToken(t, paths.OperatorTokenFile) != opTok {
		t.Error("the tokens changed across a restart")
	}
	if code, sout, serr := cmd("stop"); code != 0 {
		t.Fatalf("stop: %d %s %s", code, sout, serr)
	}
	record(p.logs.String(), p.stderr.String())
	for _, tok := range []string{agentTok, opTok} {
		if strings.Contains(outputs.String(), tok) {
			t.Error("a token value reached a command's output or the log")
		}
	}
}

// startFailure prints the end of the log when the daemon exits at once.
func TestStartReportsAFailedDaemon(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	paths := pathsFor(cfg, dirs)
	if err := os.WriteFile(paths.Log, []byte("earlier line\nthe last words of the daemon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	failing := func(*controller) (spawned, error) {
		ch := make(chan error, 1)
		ch <- inProcExit(1)
		return spawned{exited: ch, stop: func(bool) {}}, nil
	}
	var out, errb bytes.Buffer
	if code := startWith([]string{"--timeout", "5s"}, &out, &errb, failing); code != ctlExitFailed ||
		!strings.Contains(errb.String(), "the last words of the daemon") {
		t.Errorf("start of a failing daemon: %d %s %s", code, out.String(), errb.String())
	}
}

// A daemon process that was killed leaves its socket behind; the next start replaces it. A stop
// the daemon refuses is not forced without --force; with it the daemon is stopped by signal.
func TestDaemonProcessKilledThenRecovered(t *testing.T) {
	if testing.Short() {
		t.Skip("starts daemon processes")
	}
	_, cfg, dirs := daemonHome(t)
	t.Setenv(daemonChildEnv, "1")
	paths := pathsFor(cfg, dirs)
	var all bytes.Buffer
	start := func() daemonState {
		t.Helper()
		code, out, errb := cmd("start", "--timeout", "30s")
		all.WriteString(out + errb)
		if code != 0 {
			t.Fatalf("start: %d %s %s", code, out, errb)
		}
		st, err := readState(paths.State)
		if err != nil || st.PID <= 0 || st.PID == os.Getpid() {
			t.Fatalf("state: %+v %v", st, err)
		}
		return st
	}
	// A daemon left by a failed step is killed, but only while it still holds the lock: the pid
	// may belong to another process once it has gone.
	killLeft := func(pid int) {
		t.Cleanup(func() {
			if holder, _ := lockHolder(paths.Lock); holder == pid {
				_ = killPID(pid)
			}
		})
	}
	st := start()
	killLeft(st.PID)
	if err := killPID(st.PID); err != nil {
		t.Fatal(err)
	}
	c := newController(cfg, dirs)
	if !c.waitStopped(10 * time.Second) {
		t.Fatal("the killed daemon still holds the lock")
	}
	if mode(t, paths.Socket)&os.ModeSocket == 0 {
		t.Fatal("no stale socket to recover")
	}
	if _, err := net.Dial("unix", paths.Socket); err == nil {
		t.Fatal("the stale socket answers")
	}
	if code, out, _ := cmd("status"); code != ctlExitNotRunning {
		t.Errorf("status with a stale socket: %d %s", code, out)
	}

	st = start()
	killLeft(st.PID)
	if code, out, _ := cmd("status"); code != 0 || !strings.Contains(out, fmt.Sprintf("pid %d", st.PID)) {
		t.Errorf("status after recovery: %d %s", code, out)
	}

	// The daemon read its operator token at start; a different one in the file is refused.
	opTok := readToken(t, paths.OperatorTokenFile)
	other, _ := httpapi.NewToken()
	if err := httpapi.WriteTokenFile(paths.OperatorTokenFile, other); err != nil {
		t.Fatal(err)
	}
	code, out, errb := cmd("stop")
	all.WriteString(out + errb)
	if code != ctlExitFailed || !c.running() {
		t.Fatalf("a refused stop: %d %s %s", code, out, errb)
	}
	code, out, errb = cmd("stop", "--force", "--timeout", "30s")
	all.WriteString(out + errb)
	if code != 0 || c.running() {
		t.Fatalf("stop --force: %d %s %s", code, out, errb)
	}
	logs, _ := os.ReadFile(paths.Log)
	all.Write(logs)
	// Windows has no signal one process can send another to ask for a clean exit: a forced
	// stop terminates the daemon, which leaves its socket for the next start to remove.
	if goruntime.GOOS != "windows" {
		if _, err := os.Lstat(paths.Socket); !os.IsNotExist(err) {
			t.Error("the socket is left after a stop by signal")
		}
		if !strings.Contains(string(logs), "stopping on a signal") {
			t.Errorf("the forced stop was not graceful:\n%s", logs)
		}
	}
	for _, tok := range []string{readToken(t, paths.AgentTokenFile), opTok, other} {
		if strings.Contains(all.String(), tok) {
			t.Error("a token value reached a command's output or the log")
		}
	}
}

// A TCP port that is in use leaves the daemon serving on its socket, and start and status say
// so; any other failure to listen stops the daemon at start.
func TestDaemonTCPListenFailures(t *testing.T) {
	daemonHome(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	t.Setenv("REYA_BROWSER_SERVER_PORT", fmt.Sprint(busy.Addr().(*net.TCPAddr).Port))
	_, cfg, dirs := reloadHome(t)
	p := newInProc(t, nil)
	var out, errb bytes.Buffer
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("start: %d %s %s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "http            not listening: port") {
		t.Errorf("start does not say the TCP API is off:\n%s", out.String())
	}
	if code, so, se := cmd("stop"); code != 0 {
		t.Fatalf("stop: %d %s %s", code, so, se)
	}

	// An address this machine does not have cannot be listened on: the daemon does not start.
	cc := cfg
	cc.Server.Port = 0
	cc.Server.Bind = "192.0.2.1" // TEST-NET-1, never assigned to a host
	cc.Server.AllowRemote = true
	cc.Server.APIToken = "agent-token-value-0123456789"
	cc.Server.OperatorToken = "operator-token-value-0123456789"
	var serr syncBuffer
	code := serveDaemon(context.Background(), daemonSetup{Config: cc, Dirs: dirs, Log: slog.New(slog.DiscardHandler)}, &serr)
	if code != daemonExitFailed || !strings.Contains(serr.String(), "cannot listen on") {
		t.Errorf("unlistenable bind: %d %q", code, serr.String())
	}
	if held(pathsFor(cfg, dirs)) {
		t.Error("the refused daemon kept the lock")
	}
}

// A daemon with server.idle_exit stops by itself once nothing has used it for that long.
func TestDaemonIdleExit(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	cfg.Server.IdleExit = config.Duration(300 * time.Millisecond)
	logs := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- serveDaemon(context.Background(), daemonSetup{Config: cfg, Dirs: dirs,
			Log: slog.New(slog.NewTextHandler(logs, nil))}, &syncBuffer{})
	}()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(logs.String(), "idle") {
			t.Errorf("idle exit: %d\n%s", code, logs.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an idle daemon kept running")
	}
	if held(pathsFor(cfg, dirs)) {
		t.Error("the lock is held after an idle exit")
	}
}

// A stop step is bounded by its own limit, and cut short once the stop is forced.
func TestStopContextForced(t *testing.T) {
	force, forceNow := context.WithCancel(context.Background())
	ctx, cancel := stopContext(force, time.Hour, 20*time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("ended before it was forced")
	case <-time.After(50 * time.Millisecond):
	}
	forceNow()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a forced stop was not cut short")
	}
}

// The log file is private even when it existed before, and a symlink is refused.
func TestOpenLogFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if m := mode(t, path); permtest.Perm(t, path) != 0o600 {
		t.Errorf("an existing log keeps mode %v", m)
	}
	link := filepath.Join(dir, "link.log")
	permtest.Symlink(t, path, link)
	if f, err := openLogFile(link); err == nil {
		f.Close()
		t.Error("a symlinked log file was opened")
	}
	if f, err := openLogFile(dir); err == nil {
		f.Close()
		t.Error("a directory was opened as the log")
	}
}

// The daemon drops our secret variables from its environment once it has read them.
func TestScrubSecretEnv(t *testing.T) {
	t.Setenv("REYA_BROWSER_API_TOKEN", "agent-token-value-0123456789")
	t.Setenv("REYA_BROWSER_OPERATOR_TOKEN", "operator-token-value-0123456789")
	t.Setenv("REYA_BROWSER_API_TOKEN_FILE", "/some/path")
	t.Setenv("REYA_BROWSER_HOME_TEST_KEEP", "x")
	scrubSecretEnv()
	for name, want := range map[string]bool{"REYA_BROWSER_API_TOKEN": false, "REYA_BROWSER_OPERATOR_TOKEN": false,
		"REYA_BROWSER_API_TOKEN_FILE": true, "REYA_BROWSER_HOME_TEST_KEEP": true} {
		if _, ok := os.LookupEnv(name); ok != want {
			t.Errorf("%s present: %v, want %v", name, ok, want)
		}
	}
}

// killPID kills pid outright (SIGKILL on Unix, TerminateProcess on Windows).
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
