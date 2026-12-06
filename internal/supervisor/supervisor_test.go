package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

func TestMain(m *testing.M) {
	fakebrowser.RunIfRequested()
	runDaemonIfRequested()
	os.Exit(m.Run())
}

const session = "test"

type harness struct {
	s   *Supervisor
	bus *events.Broker
	sub events.Subscription
	o   Options
}

// start supervises a fake browser. mod adjusts the options.
func start(t *testing.T, cfg fakebrowser.Config, mod func(*Options)) *harness {
	t.Helper()
	root := t.TempDir()
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	o := Options{
		Session: session,
		Launch: launcher.Options{
			Path:          fakebrowser.Path(t),
			EphemeralRoot: filepath.Join(root, "tmp"),
			ManagedRoots:  []string{root},
			Headless:      true,
			Env:           fakebrowser.Env(cfg),
			StartTimeout:  10 * time.Second,
		},
		Bus:            bus,
		RunDir:         filepath.Join(root, "run"),
		HealthInterval: -1,
		Backoff:        func(int) time.Duration { return time.Millisecond },
	}
	if mod != nil {
		mod(&o)
	}
	h := &harness{bus: bus, sub: bus.Subscribe(events.Filter{Session: session}, 1024), o: o}
	t.Cleanup(h.sub.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := Start(ctx, o)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.s = s
	t.Cleanup(func() { _, _ = s.Close(context.Background(), true) })
	return h
}

// event waits for the next event of type typ and decodes its data.
func (h *harness) event(t *testing.T, typ string) map[string]any {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case e, ok := <-h.sub.C():
			if !ok {
				t.Fatalf("subscription ended waiting for %s: %v", typ, h.sub.Err())
			}
			if e.Type != typ {
				continue
			}
			var d map[string]any
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatalf("%s data: %v", typ, err)
			}
			return d
		case <-timeout:
			t.Fatalf("no %s event", typ)
		}
	}
}

// waitState waits until the supervisor is in state want.
func (h *harness) waitState(t *testing.T, want State) {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		ch := h.s.Changed()
		if h.s.State() == want {
			return
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatalf("state = %s, want %s", h.s.State(), want)
		}
	}
}

func (h *harness) instance(t *testing.T) *Instance {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	inst, err := h.s.Instance(ctx)
	if err != nil {
		t.Fatalf("Instance: %v", err)
	}
	return inst
}

// crash makes the current fake exit with code.
func (h *harness) crash(t *testing.T, code int) *Instance {
	t.Helper()
	inst := h.instance(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = inst.Browser.Conn().Browser().Call(ctx, "Fake.exit", map[string]int{"code": code}, nil)
	select {
	case <-inst.Browser.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the fake did not exit")
	}
	return inst
}

func codeOf(err error) action.Code {
	var ae *action.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func alive(pid int) bool {
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

func TestLaunchPublishesAndWritesARunRecord(t *testing.T) {
	h := start(t, fakebrowser.Config{}, nil)
	d := h.event(t, EventLaunched)
	inst := h.instance(t)
	if int(d["pid"].(float64)) != inst.Browser.PID() || d["version"] != fakebrowser.Product || d["transport"] != "pipe" {
		t.Errorf("launched = %v", d)
	}
	recs, err := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir))
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %v, %v", recs, err)
	}
	r := recs[0]
	if r.Session != session || r.PID != inst.Browser.PID() || r.DaemonPID != os.Getpid() || !r.Owned ||
		r.UserDataDir != inst.Browser.UserDataDir() || r.Exe != inst.Browser.Path() {
		t.Errorf("record = %+v", r)
	}
	if _, live := proc.LiveProcess(r); !live {
		t.Error("the record does not describe the live browser")
	}
	if i := h.s.Info(); i.State != StateRunning || i.PID != inst.Browser.PID() || i.Version != fakebrowser.Product {
		t.Errorf("Info = %+v", i)
	}
	if h.s.WorldName() == "" || inst.Worlds.Name() != h.s.WorldName() {
		t.Error("the instance does not use the supervisor's world name")
	}
}

func TestCloseIsGracefulAndCleansUp(t *testing.T) {
	h := start(t, fakebrowser.Config{}, nil)
	inst := h.instance(t)
	udd := inst.Browser.UserDataDir()
	rep, err := h.s.Close(context.Background(), false)
	if err != nil || !rep.ConfirmedGone || rep.EndedBy != proc.EndedByBrowser || !rep.RemovedUserDataDir {
		t.Fatalf("Close = %+v, %v", rep, err)
	}
	if d := h.event(t, EventExited); d["reason"] != ReasonClosed {
		t.Errorf("exited = %v", d)
	}
	if _, err := os.Stat(udd); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("profile still there: %v", err)
	}
	recs, _ := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir))
	if len(recs) != 0 {
		t.Errorf("records left: %v", recs)
	}
	if _, err := h.s.Instance(context.Background()); codeOf(err) != CodeClosed {
		t.Errorf("Instance after Close: %v", err)
	}
	again, err2 := h.s.Close(context.Background(), true)
	if err2 != nil || again.PID != rep.PID {
		t.Errorf("second Close = %+v, %v", again, err2)
	}
}

func TestCrashRestartsIntoTheSameProfile(t *testing.T) {
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Launch.EphemeralRoot = ""
		o.Launch.UserDataDir = filepath.Join(o.Launch.ManagedRoots[0], "profiles", "work")
	})
	h.event(t, EventLaunched)
	old := h.crash(t, 1)
	d := h.event(t, EventCrashed)
	if int(d["exit_code"].(float64)) != 1 || int(d["pid"].(float64)) != old.Browser.PID() {
		t.Errorf("crashed = %v", d)
	}
	r := h.event(t, EventRestarted)
	if int(r["attempt"].(float64)) != 1 {
		t.Errorf("restarted = %v", r)
	}
	h.waitState(t, StateRunning)
	inst := h.instance(t)
	if inst.Browser.PID() == old.Browser.PID() || inst.Attempt != 1 || h.s.Restarts() != 1 {
		t.Errorf("new instance pid %d attempt %d restarts %d", inst.Browser.PID(), inst.Attempt, h.s.Restarts())
	}
	if inst.Browser.UserDataDir() != old.Browser.UserDataDir() {
		t.Errorf("restarted into %s, want %s", inst.Browser.UserDataDir(), old.Browser.UserDataDir())
	}
	if inst.Browser.Conn().Policy() != old.Browser.Conn().Policy() || inst.Browser.Conn().Audit() != h.s.Audit() {
		t.Error("the policy and audit log are not shared across launches")
	}
	if inst.Worlds.Name() != old.Worlds.Name() {
		t.Error("the world name changed across the restart")
	}
	recs, _ := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir))
	if len(recs) != 1 || recs[0].PID != inst.Browser.PID() {
		t.Errorf("records after restart = %+v", recs)
	}
}

func TestRepeatedCrashesStopRestarting(t *testing.T) {
	h := start(t, fakebrowser.Config{}, func(o *Options) { o.Restart = RestartOnCrash })
	for i := range 3 {
		h.crash(t, 1)
		h.event(t, EventRestarted)
		h.waitState(t, StateRunning)
		if h.s.Restarts() != i+1 {
			t.Fatalf("restarts = %d after crash %d", h.s.Restarts(), i+1)
		}
	}
	last := h.crash(t, 1)
	h.waitState(t, StateCrashed)
	if _, err := h.s.Instance(context.Background()); codeOf(err) != browser.CodeCrashed {
		t.Errorf("Instance = %v, want %s", err, browser.CodeCrashed)
	}
	if alive(last.Browser.PID()) {
		t.Error("the last browser is still running")
	}
	if _, err := os.Stat(last.Browser.UserDataDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the ephemeral profile was kept after the final crash: %v", err)
	}
	if _, err := h.s.Close(context.Background(), false); err != nil {
		t.Errorf("Close after the final crash: %v", err)
	}
}

func TestCrashesSpreadOutKeepRestarting(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	})
	for range 5 {
		h.crash(t, 1)
		h.event(t, EventRestarted)
		h.waitState(t, StateRunning)
		mu.Lock()
		now = now.Add(2 * time.Minute)
		mu.Unlock()
	}
	if h.s.Restarts() != 5 {
		t.Errorf("restarts = %d, want 5", h.s.Restarts())
	}
}

func TestNeverRestartLeavesTheSessionCrashed(t *testing.T) {
	h := start(t, fakebrowser.Config{}, nil)
	old := h.instance(t)
	if err := killPID(old.Browser.PID()); err != nil {
		t.Fatal(err)
	}
	d := h.event(t, EventCrashed)
	if !killedBy(d["signal"]) {
		t.Errorf("crashed = %v", d)
	}
	h.waitState(t, StateCrashed)
	err := h.s.Err()
	var ae *action.Error
	if !errors.As(err, &ae) || ae.Code != browser.CodeCrashed || ae.Hint == "" || (runtime.GOOS != "windows" && !strings.Contains(ae.Message, "killed")) {
		t.Errorf("Err = %#v", err)
	}
	recs, _ := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir))
	if len(recs) != 0 {
		t.Errorf("records left: %v", recs)
	}
}

func TestHeadfulCleanExitIsUserClosed(t *testing.T) {
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Launch.Headless = false
		o.Launch.Env = append(o.Launch.Env, "DISPLAY=:99") // the fake needs no display
	})
	h.crash(t, 0)
	if d := h.event(t, EventExited); d["reason"] != ReasonUserClosed {
		t.Errorf("exited = %v", d)
	}
	h.waitState(t, StateExited)
	if _, err := h.s.Instance(context.Background()); codeOf(err) != CodeClosed {
		t.Errorf("Instance = %v, want %s", err, CodeClosed)
	}
	if h.s.Restarts() != 0 {
		t.Error("a browser closed by its user was restarted")
	}
}

func TestHeadlessCleanExitIsACrash(t *testing.T) {
	h := start(t, fakebrowser.Config{}, nil)
	h.crash(t, 0)
	h.event(t, EventCrashed)
	h.waitState(t, StateCrashed)
}

func TestEngineExitClassification(t *testing.T) {
	denied := action.New(browser.CodeEngineLicenseDenied, "the engine's license was refused", "Check the license.")
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.ClassifyExit = func(e launcher.Exit, _ string) error {
			if e.Code == 23 {
				return denied
			}
			return nil
		}
	})
	h.crash(t, 23)
	h.waitState(t, StateCrashed)
	if _, err := h.s.Instance(context.Background()); err != denied {
		t.Errorf("Instance = %v, want the engine's error", err)
	}
	if h.s.Restarts() != 0 {
		t.Error("restarted after an engine refusal")
	}
}

func TestUnresponsiveBrowserIsKilled(t *testing.T) {
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.HealthInterval = 20 * time.Millisecond
		o.HealthTimeout = 50 * time.Millisecond
		o.HealthMisses = 2
	})
	inst := h.instance(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := inst.Browser.Conn().Browser().Call(ctx, "Fake.hangVersion", nil, nil); err != nil {
		t.Fatal(err)
	}
	h.event(t, EventUnresponsive)
	h.waitState(t, StateCrashed)
	if codeOf(h.s.Err()) != browser.CodeUnresponsive {
		t.Errorf("Err = %v", h.s.Err())
	}
	if e, _ := inst.Browser.Exit(); !killedBy(e.Signal) {
		t.Errorf("exit = %+v, want SIGKILL", e)
	}
}

func TestHealthyBrowserStaysRunning(t *testing.T) {
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		// Generous: one slow ping on a loaded machine must not end it.
		o.HealthInterval = 10 * time.Millisecond
		o.HealthTimeout = 5 * time.Second
		o.HealthMisses = 3
	})
	inst := h.instance(t)
	// Wait until a good number of pings ran, as the audit log shows.
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for h.s.Audit().Sent("Browser.getVersion") < 10 {
		select {
		case <-deadline:
			t.Fatalf("only %d health pings ran", h.s.Audit().Sent("Browser.getVersion"))
		case <-inst.Browser.Done():
			t.Fatal("the browser exited")
		case <-tick.C:
		}
	}
	if h.s.State() != StateRunning {
		t.Errorf("state = %s", h.s.State())
	}
}

func TestLostPipeIsNoticedWithoutPings(t *testing.T) {
	// The fake keeps running after its pipe closes, like a wedged browser;
	// no health pings run, so only the connection's end can reveal it.
	h := start(t, fakebrowser.Config{IgnoreEOF: true}, nil)
	inst := h.instance(t)
	_ = inst.Browser.Conn().Close()
	h.event(t, EventUnresponsive)
	h.waitState(t, StateCrashed)
	if codeOf(h.s.Err()) != browser.CodeUnresponsive || alive(inst.Browser.PID()) {
		t.Errorf("Err = %v, browser alive %v", h.s.Err(), alive(inst.Browser.PID()))
	}
}

func TestCloseDuringRestartBackoff(t *testing.T) {
	release := make(chan struct{})
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Backoff = func(int) time.Duration { close(release); return time.Hour }
	})
	h.crash(t, 1)
	<-release
	h.waitState(t, StateRestarting)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := h.s.Close(context.Background(), false); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited for the backoff")
	}
	if h.s.State() != StateClosed {
		t.Errorf("state = %s", h.s.State())
	}
}

func TestInstanceWaitsForARestart(t *testing.T) {
	gate := make(chan struct{})
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Setup = func(ctx context.Context, inst *Instance) error {
			if inst.Attempt > 0 {
				<-gate
			}
			return nil
		}
	})
	old := h.crash(t, 1)
	h.waitState(t, StateRestarting)
	got := make(chan *Instance, 1)
	go func() {
		inst, err := h.s.Instance(context.Background())
		if err != nil {
			t.Errorf("Instance: %v", err)
		}
		got <- inst
	}()
	close(gate)
	select {
	case inst := <-got:
		if inst == nil || inst.Browser.PID() == old.Browser.PID() {
			t.Errorf("Instance returned %v", inst)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Instance did not return after the restart")
	}
}

func TestNoticesReachTheBus(t *testing.T) {
	h := start(t, fakebrowser.Config{}, nil)
	h.crash(t, 1)
	if d := h.event(t, "cdp.disconnected"); d["error"] == nil {
		t.Errorf("cdp.disconnected = %v", d)
	}
}

func TestDefaultBackoff(t *testing.T) {
	for i, want := range []time.Duration{time.Second, time.Second, 2 * time.Second, 4 * time.Second} {
		if got := DefaultBackoff(i); got != want {
			t.Errorf("DefaultBackoff(%d) = %s, want %s", i, got, want)
		}
	}
}

func TestLastLines(t *testing.T) {
	if got := lastLines("a\nb\nc\n", 2, 100); got != "b\nc" {
		t.Errorf("lastLines = %q", got)
	}
	if got := lastLines("abcdef", 5, 3); got != "def" {
		t.Errorf("lastLines = %q", got)
	}
}

// --- orphan sweep -------------------------------------------------------

// daemonEnv carries the configuration of a test daemon process.
const daemonEnv = "REYA_SUPERVISOR_TESTDAEMON"

type daemonConfig struct {
	RunDir string `json:"run_dir"`
	Root   string `json:"root"`
	// Chrome, when set, is a real browser to run instead of the fake.
	Chrome    string   `json:"chrome,omitempty"`
	ExtraArgs []string `json:"extra_args,omitempty"`
}

// runDaemonIfRequested makes this process act as a daemon that supervises
// one wedged fake browser (it ignores the end of its pipe, as a hung
// browser would) until its stdin closes or it is killed.
func runDaemonIfRequested() {
	v := os.Getenv(daemonEnv)
	if v == "" {
		return
	}
	var c daemonConfig
	if err := json.Unmarshal([]byte(v), &c); err != nil {
		os.Exit(2)
	}
	lo := launcher.Options{
		Headless: true, StartTimeout: 60 * time.Second, EphemeralRoot: filepath.Join(c.Root, "tmp"),
		ManagedRoots: []string{c.Root}, ExtraArgs: c.ExtraArgs, AllowUnsafeArgs: true,
	}
	if c.Chrome != "" {
		lo.Path = c.Chrome
	} else {
		lo.Path, _ = os.Executable()
		lo.Env = fakebrowser.Env(fakebrowser.Config{IgnoreEOF: true, Children: 2, Lifetime: time.Minute})
	}
	s, err := Start(context.Background(), Options{Session: "orphan", Launch: lo, RunDir: c.RunDir, HealthInterval: -1})
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	inst, _ := s.Instance(context.Background())
	fmt.Println("ready", inst.Browser.PID(), inst.Browser.UserDataDir())
	_, _ = io.Copy(io.Discard, os.Stdin)
	_, _ = s.Close(context.Background(), true)
	os.Exit(0)
}

// stranded returns a browser left running by a dead daemon, with its run
// record (session "orphan"), and fails the test unless it is running. On
// macOS it is the real thing (see orphan). On Linux the launcher has the
// kernel kill a browser with its daemon (a parent-death signal), so a real
// daemon's browser dies on its own a moment after the daemon, and a test
// built on it would pass without the sweep doing anything; there the
// fixture is a detached fake with a record naming a dead daemon.
func stranded(t *testing.T, runDir, root string) (int, string) {
	t.Helper()
	var pid int
	var udd string
	if runtime.GOOS == "darwin" {
		pid, udd = orphan(t, runDir, root)
	} else {
		pid, udd = detachedOrphan(t, runDir, root)
	}
	if !alive(pid) {
		t.Fatalf("the fixture browser %d is not running", pid)
	}
	return pid, udd
}

// detachedOrphan starts a fake browser that is not this process's
// descendant and writes the run record a daemon would have left for it,
// naming a daemon pid that has exited.
func detachedOrphan(t *testing.T, runDir, root string) (int, string) {
	t.Helper()
	dead := exec.Command(fakebrowser.Path(t), "-test.run=^$") // a process that is gone at once
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	udd := filepath.Join(root, "profiles", "orphan", "user-data")
	if err := os.MkdirAll(udd, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+udd)
	p, err := proc.Info(pid)
	if err != nil {
		t.Fatal(err)
	}
	rec := proc.RunRecord{Session: "orphan", PID: pid, PGID: pid, ProcStart: p.Start, UserDataDir: udd,
		Exe: fakebrowser.Path(t), DaemonPID: dead.Process.Pid, StartedAt: time.Now(), Owned: true}
	if err := proc.WriteRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), rec); err != nil {
		t.Fatal(err)
	}
	return pid, udd
}

// orphan starts a test daemon, waits until its browser runs, and kills the
// daemon with SIGKILL. It returns the browser's pid and profile. On Linux the
// browser dies with the daemon (see stranded).
func orphan(t *testing.T, runDir, root string) (int, string) {
	t.Helper()
	return orphanOf(t, daemonConfig{RunDir: runDir, Root: root})
}

func orphanOf(t *testing.T, c daemonConfig) (int, string) {
	t.Helper()
	root := c.Root
	raw, _ := json.Marshal(c)
	cmd := exec.Command(fakebrowser.Path(t), "-test.run=^$")
	cmd.Env = append(os.Environ(), daemonEnv+"="+string(raw))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("test daemon: %v", err)
	}
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("test daemon said %q", line)
	}
	pid, _ := strconv.Atoi(f[1])
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	// Whatever happens below, never leave the fake running.
	t.Cleanup(func() {
		_, _ = proc.KillByUserDataDir(context.Background(), f[2], proc.KillOptions{Roots: []string{root}})
	})
	return pid, f[2]
}

// remaining lists live processes started with the profile dir.
func remaining(t *testing.T, dir string) []int {
	t.Helper()
	procs, err := proc.List()
	if err != nil {
		t.Fatal(err)
	}
	m := proc.NewDirMatcher(dir)
	var out []int
	for _, p := range procs {
		if !p.Zombie && m.Match(p) {
			out = append(out, p.PID)
		}
	}
	return out
}

// bystander starts a process that carries a --user-data-dir and is not a
// descendant of this process (so only the sweep's ownership rules can spare
// it). It is stopped when the test ends.
func bystander(t *testing.T, dir string) int {
	t.Helper()
	return fakebrowser.StartDetached(t, time.Minute, "--type=renderer", "--user-data-dir="+dir)
}

// child starts a process with a --user-data-dir that is a child of this
// process. It is stopped when the test ends.
func child(t *testing.T, dir string) int {
	t.Helper()
	cfg, _ := json.Marshal(fakebrowser.Config{Role: "child", Lifetime: time.Minute})
	cmd := exec.Command(fakebrowser.Path(t), "--type=renderer", "--user-data-dir="+dir)
	cmd.Env = append(os.Environ(), fakebrowser.EnvConfig+"="+string(cfg))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func sweepAndCheck(t *testing.T, runDir, root, udd string, browserPID int, wantSession string) SweepResult {
	t.Helper()
	outside := bystander(t, filepath.Join(t.TempDir(), "elsewhere"))
	mine := child(t, filepath.Join(root, "profiles", "mine")) // spared as this process's descendant
	if !alive(browserPID) {
		t.Fatal("the stranded browser is not running before the sweep")
	}
	bus := events.New(events.Config{})
	defer bus.Close()
	sub := bus.Subscribe(events.Filter{Session: events.AllSessions, Types: []string{EventExited}}, 16)
	defer sub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := SweepOrphans(ctx, SweepOptions{RunDir: runDir, Roots: []string{root}, Bus: bus})
	if err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	if left := remaining(t, udd); len(left) != 0 {
		t.Errorf("processes left in the profile: %v", left)
	}
	if recs, _ := proc.ReadRunRecords(filepath.Join(runDir, proc.RunRecordSubdir)); len(recs) != 0 {
		t.Errorf("records left: %+v", recs)
	}
	if !alive(outside) || !alive(mine) {
		t.Error("the sweep ended a process it does not own")
	}
	if alive(browserPID) {
		t.Errorf("the stranded browser %d is still running", browserPID)
	}
	if len(res.Reaped) != 1 || res.Reaped[0].Session != wantSession || !res.Reaped[0].Report.ConfirmedGone {
		t.Fatalf("result = %+v", res)
	}
	select {
	case e := <-sub.C():
		var d map[string]any
		_ = json.Unmarshal(e.Data, &d)
		if d["reason"] != ReasonOrphanReaped || e.Session != wantSession {
			t.Errorf("event = %s %v", e.Session, d)
		}
	case <-time.After(5 * time.Second):
		t.Error("no browser.exited event")
	}
	return res
}

func TestSweepEndsTheBrowsersOfADeadDaemon(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	pid, udd := stranded(t, runDir, root)
	if res := sweepAndCheck(t, runDir, root, udd, pid, "orphan"); len(res.StaleRecords) != 0 {
		t.Errorf("result = %+v", res)
	}
}

func TestSweepEndsStraysWithoutARecord(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	pid, udd := stranded(t, runDir, root)
	if err := proc.RemoveRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), "orphan"); err != nil {
		t.Fatal(err)
	}
	sweepAndCheck(t, runDir, root, udd, pid, "")
}

func TestSweepLeavesLiveDaemonsAlone(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	dir := filepath.Join(root, "profiles", "busy")
	other := bystander(t, dir) // stands in for both a live daemon and its browser; not our descendant
	rec := proc.RunRecord{Session: "busy", PID: other, PGID: other, UserDataDir: dir, Exe: fakebrowser.Path(t),
		DaemonPID: other, StartedAt: time.Now(), Owned: true}
	if err := proc.WriteRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), rec); err != nil {
		t.Fatal(err)
	}
	self := rec
	self.Session, self.DaemonPID = "mine", os.Getpid()
	if err := proc.WriteRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), self); err != nil {
		t.Fatal(err)
	}
	res, err := SweepOrphans(context.Background(), SweepOptions{RunDir: runDir, Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Reaped) != 0 || len(res.StaleRecords) != 0 || !alive(other) {
		t.Errorf("result = %+v, bystander alive %v", res, alive(other))
	}
	recs, _ := proc.ReadRunRecords(filepath.Join(runDir, proc.RunRecordSubdir))
	if len(recs) != 2 {
		t.Errorf("records = %+v", recs)
	}
}

func TestSweepRemovesStaleRecords(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	dead := exec.Command(fakebrowser.Path(t), "-test.run=^$") // a process that is gone at once
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	rec := proc.RunRecord{Session: "gone", PID: dead.Process.Pid, UserDataDir: filepath.Join(root, "profiles", "gone"),
		DaemonPID: dead.Process.Pid, StartedAt: time.Now(), Owned: true}
	if err := proc.WriteRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), rec); err != nil {
		t.Fatal(err)
	}
	res, err := SweepOrphans(context.Background(), SweepOptions{RunDir: runDir, Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.StaleRecords) != 1 || res.StaleRecords[0] != "gone" || len(res.Reaped) != 0 {
		t.Errorf("result = %+v", res)
	}
}

func TestInside(t *testing.T) {
	root := t.TempDir()
	for _, c := range []struct {
		dir  string
		want bool
	}{
		{filepath.Join(root, "a"), true},
		{filepath.Join(root, "a", "b"), true},
		{root, false},
		{root + "x", false},
		{"/", false},
	} {
		if got := inside(c.dir, []string{root}); got != c.want {
			t.Errorf("inside(%q) = %v, want %v", c.dir, got, c.want)
		}
	}
	if inside(filepath.Join(root, "a"), []string{"/"}) {
		t.Error("/ must never be a root")
	}
}

func TestSweepRefusesRootsThatAreTooWide(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if runtime.GOOS == "windows" {
		// os.UserHomeDir reads USERPROFILE there; browsers keep profiles under LOCALAPPDATA.
		t.Setenv("USERPROFILE", home)
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}
	victim := bystander(t, filepath.Join(home, "other-app", "profile"))
	link := filepath.Join(t.TempDir(), "to-home")
	permtest.Symlink(t, home, link)
	for _, root := range []string{home, filepath.Dir(home), link, "/"} {
		res, err := SweepOrphans(context.Background(), SweepOptions{Roots: []string{root}})
		if err == nil || len(res.Reaped) != 0 {
			t.Errorf("SweepOrphans(root %s) = %+v, %v; want a refusal", root, res, err)
		}
	}
	if !alive(victim) {
		t.Error("a refused sweep ended a process")
	}
}

// killPID ends pid at once: SIGKILL on Unix, TerminateProcess on Windows.
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// killedBy reports whether sig is what a hard kill leaves: SIGKILL on Unix; on Windows, where a
// terminated process has only an exit code, no signal at all.
func killedBy(sig any) bool {
	if runtime.GOOS == "windows" {
		return sig == nil || sig == ""
	}
	return sig == syscall.SIGKILL.String()
}
