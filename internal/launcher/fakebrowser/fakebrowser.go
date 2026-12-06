// Package fakebrowser lets tests launch a process that speaks CDP over the
// debugging pipe like a Chromium browser, without needing one. The test
// binary re-executes itself; instead of running tests it reads NUL-delimited
// JSON commands on fd 3 and answers on fd 4.
//
// A test package opts in from its TestMain:
//
//	func TestMain(m *testing.M) {
//		fakebrowser.RunIfRequested() // never returns inside a fake
//		os.Exit(m.Run())
//	}
//
// and launches the fake with the launcher:
//
//	launcher.Launch(ctx, launcher.Options{Path: fakebrowser.Path(t), Env: fakebrowser.Env(cfg), ...})
//
// Besides the commands a browser answers (Browser.getVersion, Browser.close,
// Target.*), the fake understands commands that tests send to steer it:
// Fake.exit {code} exits at once, Fake.hang stops all replies, and
// Fake.hangVersion stops replies to Browser.getVersion only.
//
// Safety: a fake exits when its debugging pipe closes (as Chrome does, unless
// Config.IgnoreEOF), and after Config.Lifetime at the latest; its children
// exit when it is gone.
package fakebrowser

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
)

// EnvConfig names the environment variable that carries the JSON Config.
const EnvConfig = "REYA_FAKEBROWSER"

// DefaultLifetime bounds how long a fake lives.
const DefaultLifetime = 2 * time.Minute

// Product is what the fake reports as its product.
const Product = "Chrome/140.0.7339.80"

// Config describes how a fake behaves.
type Config struct {
	// Stderr is written to stderr at start.
	Stderr string `json:"stderr,omitempty"`
	// ExitCode makes the fake exit at once with that code (after Stderr),
	// without reading the pipe.
	ExitCode *int `json:"exit_code,omitempty"`
	// Silent makes the fake read commands but never answer.
	Silent bool `json:"silent,omitempty"`
	// IgnoreTERM makes the fake ignore SIGTERM.
	IgnoreTERM bool `json:"ignore_term,omitempty"`
	// IgnoreClose makes the fake answer Browser.close without exiting.
	IgnoreClose bool `json:"ignore_close,omitempty"`
	// Children is the number of helper processes to start. They carry
	// --type=renderer and the fake's --user-data-dir, like browser helpers.
	Children int `json:"children,omitempty"`
	// ChildIgnoreTERM makes the children ignore SIGTERM.
	ChildIgnoreTERM bool `json:"child_ignore_term,omitempty"`
	// ArgsFile, when set, receives the fake's argv and environment as JSON
	// ({"args":[...],"env":[...]}) at start.
	ArgsFile string `json:"args_file,omitempty"`
	// IgnoreEOF keeps the fake running after its debugging pipe closes (a
	// wedged browser), until a signal or Lifetime ends it.
	IgnoreEOF bool `json:"ignore_eof,omitempty"`
	// ShutdownDelay makes the fake, on Browser.close, answer, close its end of
	// the debugging pipe and only exit after this long, as a browser writing
	// out its profile does.
	ShutdownDelay time.Duration `json:"shutdown_delay,omitempty"`
	// Lifetime bounds how long the fake lives. 0 means DefaultLifetime.
	Lifetime time.Duration `json:"lifetime,omitempty"`

	Role string `json:"role,omitempty"` // internal: "child", "spawn", "standalone"
}

// Env returns the environment entry that makes a launched test binary behave
// as cfg describes. Pass it in launcher.Options.Env.
func Env(cfg Config) []string {
	raw, _ := json.Marshal(cfg)
	return []string{EnvConfig + "=" + string(raw)}
}

// Path returns the executable to launch: the running test binary.
func Path(t testing.TB) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatalf("fakebrowser: %v", err)
	}
	return p
}

// RunIfRequested turns the current process into a fake when it was started
// as one. It returns immediately otherwise. Call it first in TestMain.
func RunIfRequested() {
	v := os.Getenv(EnvConfig)
	if v == "" {
		return
	}
	var cfg Config
	if err := json.Unmarshal([]byte(v), &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fakebrowser: bad config:", err)
		os.Exit(2)
	}
	if runtime.GOOS == "windows" && cfg.Role == "" {
		// Diagnostic for start-up timeouts on Windows: a launch that times out with this as the
		// browser's last output had a running fake. It comes before any configured output, so
		// tests of that output still see theirs last.
		fmt.Fprintln(os.Stderr, "fakebrowser: started")
	}
	os.Exit(run(cfg))
}

// Args is what ArgsFile receives.
type Args struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

// ReadArgs reads an ArgsFile.
func ReadArgs(path string) (Args, error) {
	var a Args
	b, err := os.ReadFile(path)
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal(b, &a)
}

func run(cfg Config) int {
	lifetime := time.After(cmp.Or(cfg.Lifetime, DefaultLifetime))
	switch cfg.Role {
	case "child":
		return runChild(cfg, lifetime)
	case "spawn":
		return runSpawn(cfg)
	case "standalone":
		<-lifetime
		return 0
	}
	if cfg.ArgsFile != "" {
		raw, _ := json.Marshal(Args{Args: os.Args, Env: os.Environ()})
		_ = os.WriteFile(cfg.ArgsFile, raw, 0o600)
	}
	if cfg.Stderr != "" {
		fmt.Fprint(os.Stderr, cfg.Stderr)
	}
	if cfg.ExitCode != nil {
		return *cfg.ExitCode
	}
	if cfg.IgnoreTERM {
		signal.Ignore(syscall.SIGTERM)
	}
	// Helpers must not inherit the debugging pipe, or its end-of-file would
	// never reach the client.
	in, out := debugPipes()
	if in == nil || out == nil {
		fmt.Fprintln(os.Stderr, "fakebrowser: no debugging pipe")
		return 3
	}
	children := startChildren(cfg)
	defer func() {
		for _, c := range children {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	}()

	f := &fake{cfg: cfg, out: out, silent: cfg.Silent}
	exit := make(chan int, 1)
	go func() { exit <- f.serve(in) }()
	select {
	case code := <-exit:
		return code
	case <-lifetime:
		return 0
	}
}

type fake struct {
	cfg Config

	mu          sync.Mutex
	out         *os.File
	silent      bool
	hangVersion bool
}

type message struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
}

// serve answers commands until the pipe closes (exit 0, like Chrome) or a
// command asks it to exit.
func (f *fake) serve(in io.Reader) int {
	r := bufio.NewReader(in)
	for {
		frame, err := r.ReadBytes(0)
		if err != nil {
			if f.cfg.IgnoreEOF {
				select {} // until a signal or the lifetime ends the process
			}
			return 0
		}
		frame = bytes.TrimSuffix(frame, []byte{0})
		var m message
		if json.Unmarshal(frame, &m) != nil {
			continue
		}
		if code, exit := f.handle(m); exit {
			return code
		}
	}
}

func (f *fake) handle(m message) (code int, exit bool) {
	f.mu.Lock()
	silent, hangVersion := f.silent, f.hangVersion
	f.mu.Unlock()
	switch m.Method {
	case "Fake.exit":
		var p struct {
			Code int `json:"code"`
		}
		_ = json.Unmarshal(m.Params, &p)
		return p.Code, true
	case "Fake.hang":
		f.mu.Lock()
		f.silent = true
		f.mu.Unlock()
		return 0, false
	case "Fake.hangVersion":
		f.mu.Lock()
		f.hangVersion = true
		f.mu.Unlock()
		f.reply(m, map[string]any{})
		return 0, false
	}
	if silent || (hangVersion && m.Method == "Browser.getVersion") {
		return 0, false
	}
	switch m.Method {
	case "Browser.getVersion":
		f.reply(m, map[string]any{
			"protocolVersion": "1.3", "product": Product, "revision": "@fake",
			"userAgent": "Mozilla/5.0 (fake) Chrome/140.0.0.0 Safari/537.36", "jsVersion": "14.0",
		})
	case "Browser.close":
		f.reply(m, map[string]any{})
		if f.cfg.ShutdownDelay > 0 && !f.cfg.IgnoreClose {
			f.mu.Lock()
			_ = f.out.Close()
			f.mu.Unlock()
			time.Sleep(f.cfg.ShutdownDelay)
		}
		if !f.cfg.IgnoreClose {
			return 0, true
		}
	case "Target.getTargets":
		f.reply(m, map[string]any{"targetInfos": []any{}})
	default:
		f.reply(m, map[string]any{})
	}
	return 0, false
}

func (f *fake) reply(m message, result any) {
	raw, _ := json.Marshal(map[string]any{"id": m.ID, "sessionId": m.SessionID, "result": result})
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = f.out.Write(append(raw, 0))
}

func userDataDirArg(args []string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
			return v
		}
	}
	return ""
}

func startChildren(cfg Config) []*exec.Cmd {
	if cfg.Children == 0 {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	childCfg, _ := json.Marshal(Config{Role: "child", IgnoreTERM: cfg.ChildIgnoreTERM, Lifetime: cfg.Lifetime})
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, EnvConfig+"=") })
	env = append(env, EnvConfig+"="+string(childCfg))
	var out []*exec.Cmd
	for i := range cfg.Children {
		args := []string{"--type=renderer", fmt.Sprintf("--renderer-client-id=%d", i+1)}
		if d := userDataDirArg(os.Args); d != "" {
			args = append(args, "--user-data-dir="+d)
		}
		c := exec.Command(self, args...)
		c.Env = env
		c.Stderr = os.Stderr
		if c.Start() == nil {
			out = append(out, c)
		}
	}
	return out
}

func runChild(cfg Config, lifetime <-chan time.Time) int {
	if cfg.IgnoreTERM {
		signal.Ignore(syscall.SIGTERM)
	}
	parent := os.Getppid()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-lifetime:
			return 0
		case <-tick.C:
			if os.Getppid() != parent || parentGone(parent) {
				return 0
			}
		}
	}
}

// StartDetached starts a stand-in process with args (for example a
// --user-data-dir switch) that is not a descendant of the caller: a helper
// starts it and exits, so it is re-parented to the system. It lives until
// lifetime ends or it is signalled, and is killed when the test ends (only
// if the pid still names the same process). It returns its pid.
func StartDetached(t testing.TB, lifetime time.Duration, args ...string) int {
	t.Helper()
	cfg, _ := json.Marshal(Config{Role: "spawn", Lifetime: lifetime})
	cmd := exec.Command(Path(t), args...)
	cmd.Env = append(os.Environ(), EnvConfig+"="+string(cfg))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fakebrowser: start a detached process: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		t.Fatalf("fakebrowser: the spawner said %q", out)
	}
	start := processStart(pid)
	t.Cleanup(func() {
		if start != 0 && processStart(pid) == start {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	return pid
}

// processStart identifies one process instance (0 if pid is gone).
func processStart(pid int) uint64 {
	p, err := proc.Info(pid)
	if err != nil || p.Zombie {
		return 0
	}
	return p.Start
}

// runSpawn starts a standalone copy of this process with the same
// arguments, prints its pid and exits without waiting for it.
func runSpawn(cfg Config) int {
	self, err := os.Executable()
	if err != nil {
		return 2
	}
	standalone, _ := json.Marshal(Config{Role: "standalone", Lifetime: cfg.Lifetime})
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, EnvConfig+"=") })
	c := exec.Command(self, os.Args[1:]...)
	c.Env = append(env, EnvConfig+"="+string(standalone))
	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "fakebrowser: spawn:", err)
		return 2
	}
	fmt.Println(c.Process.Pid)
	return 0
}
