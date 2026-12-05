// Package fakechrome lets tests start processes that look like a Chrome browser to process
// inspection, without needing Chrome: the test binary re-executes itself and, instead of running
// tests, behaves as configured (prints a version, carries a --user-data-dir argument, spawns child
// processes, ignores SIGTERM, exits with a given code...).
//
// A test package opts in from its TestMain:
//
//	func TestMain(m *testing.M) {
//		fakechrome.RunIfRequested() // never returns inside a fake process
//		os.Exit(m.Run())
//	}
//
// Then Start runs a long-lived fake browser, and Binary returns an executable path that other code
// (discovery, the launcher) can exec as if it were Chrome.
//
// Safety: every fake ends on its own. A fake started by Start exits when the test closes its
// stdin (and kills its children first). Children exit when their parent goes away, and every fake
// has a maximum lifetime. Cleanup only signals processes through the exec.Cmd handles that started
// them, never by pid lookup, so it cannot touch an unrelated process.
package fakechrome

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// envConfig carries the JSON Config to a fake started by Start.
const envConfig = "REYA_FAKECHROME"

// sidecarSuffix names the config file next to a Binary path.
const sidecarSuffix = ".fakechrome.json"

// DefaultVersion is printed for --version when Config.Version is empty.
const DefaultVersion = "Google Chrome 140.0.7339.80"

// DefaultLifetime bounds how long any fake process lives.
const DefaultLifetime = 2 * time.Minute

// Config describes how a fake behaves.
type Config struct {
	// Version is printed (plus a newline) when the fake is run with --version.
	Version string `json:"version,omitempty"`
	// Stderr is written to stderr at start.
	Stderr string `json:"stderr,omitempty"`
	// ExitCode, when set, makes the fake exit immediately with that code (after writing Stderr).
	ExitCode *int `json:"exit_code,omitempty"`
	// IgnoreTERM makes the fake ignore SIGTERM, so only SIGKILL ends it.
	IgnoreTERM bool `json:"ignore_term,omitempty"`
	// Children is the number of child processes to spawn (they carry --type=renderer and no
	// --user-data-dir, like Chrome's helper processes).
	Children int `json:"children,omitempty"`
	// ChildIgnoreTERM makes the children ignore SIGTERM.
	ChildIgnoreTERM bool `json:"child_ignore_term,omitempty"`
	// Lifetime is the maximum time the fake lives. 0 means DefaultLifetime.
	Lifetime time.Duration `json:"lifetime,omitempty"`

	// Internal: set by Start and by the parent of a child.
	Role           string `json:"role,omitempty"` // "", "child"
	ExitOnStdinEOF bool   `json:"exit_on_stdin_eof,omitempty"`
}

// RunIfRequested turns the current process into a fake when it was started as one (by Start,
// by a Binary path, or as a fake's child). It returns immediately otherwise. Call it first thing
// in TestMain.
func RunIfRequested() {
	cfg, ok := requested()
	if !ok {
		return
	}
	os.Exit(run(cfg))
}

func requested() (Config, bool) {
	var raw []byte
	if v := os.Getenv(envConfig); v != "" {
		raw = []byte(v)
	} else if b, err := os.ReadFile(os.Args[0] + sidecarSuffix); err == nil {
		raw = b
	} else {
		return Config{}, false
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fakechrome: bad config:", err)
		os.Exit(2)
	}
	return cfg, true
}

func run(cfg Config) int {
	if cfg.Stderr != "" {
		fmt.Fprint(os.Stderr, cfg.Stderr)
	}
	if slices.Contains(os.Args[1:], "--version") {
		fmt.Println(cmp.Or(cfg.Version, DefaultVersion))
		return 0
	}
	if cfg.ExitCode != nil {
		return *cfg.ExitCode
	}
	if cfg.IgnoreTERM {
		signal.Ignore(syscall.SIGTERM)
	}
	lifetime := time.After(cmp.Or(cfg.Lifetime, DefaultLifetime))

	if cfg.Role == "child" {
		parent := os.Getppid()
		fmt.Printf("ready %d\n", os.Getpid())
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-lifetime:
				return 0
			case <-tick.C:
				if os.Getppid() != parent || parentGone(parent) { // orphaned: the fake browser is gone
					return 0
				}
			}
		}
	}

	children, pids, err := spawnChildren(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakechrome:", err)
		return 3
	}
	defer func() {
		for _, c := range children {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	}()
	fields := []string{"ready", strconv.Itoa(os.Getpid())}
	for _, p := range pids {
		fields = append(fields, strconv.Itoa(p))
	}
	fmt.Println(strings.Join(fields, " "))

	stdinEOF := make(chan struct{})
	if cfg.ExitOnStdinEOF {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			close(stdinEOF)
		}()
	}
	select {
	case <-lifetime:
	case <-stdinEOF:
	}
	return 0
}

func spawnChildren(cfg Config) ([]*exec.Cmd, []int, error) {
	if cfg.Children == 0 {
		return nil, nil, nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	childCfg := Config{Role: "child", IgnoreTERM: cfg.ChildIgnoreTERM, Lifetime: cfg.Lifetime}
	env := withConfig(os.Environ(), childCfg)
	var cmds []*exec.Cmd
	var pids []int
	for i := range cfg.Children {
		c := exec.Command(self, "--type=renderer", "--renderer-client-id="+strconv.Itoa(i+1))
		c.Env = env
		c.Stderr = os.Stderr
		out, err := c.StdoutPipe()
		if err != nil {
			return cmds, nil, err
		}
		if err := c.Start(); err != nil {
			return cmds, nil, err
		}
		cmds = append(cmds, c)
		if _, err := readReady(out, 10*time.Second); err != nil {
			return cmds, nil, fmt.Errorf("child %d: %w", i, err)
		}
		pids = append(pids, c.Process.Pid)
	}
	return cmds, pids, nil
}

// Options configures Start.
type Options struct {
	// UserDataDir, when set, is passed as --user-data-dir=<UserDataDir>.
	UserDataDir string
	// Args are extra arguments appended after the user-data-dir.
	Args []string
	// IgnoreTERM, Children, ChildIgnoreTERM and Lifetime are as in Config.
	IgnoreTERM      bool
	Children        int
	ChildIgnoreTERM bool
	Lifetime        time.Duration
}

// Proc is a running fake browser.
type Proc struct {
	PID       int
	ChildPIDs []int
	Args      []string // argv including argv[0]
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	exited    chan struct{}
}

// Exited reports whether the fake browser process itself has exited (and been reaped).
func (p *Proc) Exited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// Wait blocks until the fake browser process exits or d elapses, and reports whether it exited.
func (p *Proc) Wait(d time.Duration) bool {
	select {
	case <-p.exited:
		return true
	case <-time.After(d):
		return false
	}
}

// Start runs a fake browser and waits until it (and its children) are ready. The process is
// stopped in t.Cleanup. The calling test binary must call RunIfRequested in TestMain.
func Start(t testing.TB, o Options) *Proc {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	var args []string
	if o.UserDataDir != "" {
		args = append(args, "--user-data-dir="+o.UserDataDir)
	}
	args = append(args, o.Args...)
	cfg := Config{
		IgnoreTERM: o.IgnoreTERM, Children: o.Children, ChildIgnoreTERM: o.ChildIgnoreTERM,
		Lifetime: o.Lifetime, ExitOnStdinEOF: true,
	}
	cmd := exec.Command(self, args...)
	cmd.Env = withConfig(os.Environ(), cfg)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("fakechrome: start: %v", err)
	}
	p := &Proc{PID: cmd.Process.Pid, Args: append([]string{self}, args...), cmd: cmd, stdin: stdin, exited: make(chan struct{})}
	t.Cleanup(p.stop)

	fields, err := readReady(stdout, 15*time.Second)
	// Reap promptly so a killed fake does not linger as a zombie.
	go func() {
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		close(p.exited)
	}()
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	for _, f := range fields[2:] {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("fakechrome: bad ready line %q", strings.Join(fields, " "))
		}
		p.ChildPIDs = append(p.ChildPIDs, pid)
	}
	return p
}

// stop closes stdin (the fake kills its children and exits), then kills the fake through its
// own exec.Cmd handle if it is still running.
func (p *Proc) stop() {
	_ = p.stdin.Close()
	if p.Wait(3 * time.Second) {
		return
	}
	_ = p.cmd.Process.Kill()
	p.Wait(3 * time.Second)
}

// Binary returns the path of an executable that behaves as cfg describes when run (for example a
// fake Chrome whose --version prints cfg.Version). The path is a symlink to the test binary inside
// a fresh temp dir, named name (e.g. "google-chrome"), with its config stored next to it.
// The calling test binary must call RunIfRequested in TestMain.
func Binary(t testing.TB, name string, cfg Config) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	return BinaryAt(t, filepath.Join(t.TempDir(), name), self, cfg)
}

// BinaryAt is Binary with an explicit path (its parent directories are created). self is the
// test binary to link to.
func BinaryAt(t testing.TB, path, self string, cfg Config) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	if err := os.Symlink(self, path); err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	if err := os.WriteFile(path+sidecarSuffix, raw, 0o644); err != nil {
		t.Fatalf("fakechrome: %v", err)
	}
	return path
}

func readReady(r io.Reader, timeout time.Duration) ([]string, error) {
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		ch <- res{line, err}
	}()
	select {
	case got := <-ch:
		fields := strings.Fields(got.line)
		if len(fields) < 2 || fields[0] != "ready" {
			return nil, fmt.Errorf("fake did not report ready (got %q, err %v)", got.line, got.err)
		}
		return fields, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("fake not ready after %s", timeout)
	}
}

func withConfig(env []string, cfg Config) []string {
	raw, _ := json.Marshal(cfg)
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, envConfig+"=") {
			out = append(out, kv)
		}
	}
	return append(out, envConfig+"="+string(raw))
}
