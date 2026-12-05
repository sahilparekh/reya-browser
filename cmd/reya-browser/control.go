package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// Exit codes of `start`, `stop` and `status`.
const (
	ctlExitFailed     = 1 // start: did not come up; stop: did not stop; status: running but not answering
	ctlExitUsage      = 2
	ctlExitNotRunning = 3 // status: no daemon runs for this directory
)

// health is the answer of GET /v1/health.
type health struct {
	Service   string `json:"service"`
	Version   string `json:"version"`
	API       int    `json:"api"`
	PID       int    `json:"pid"`
	UptimeS   int    `json:"uptime_s"`
	Sessions  *int   `json:"sessions,omitempty"`
	Listeners []struct {
		Network string `json:"network"`
		Address string `json:"address"`
	} `json:"listeners"`
	// KeysError says why the API key file cannot be used (every key is refused meanwhile).
	KeysError string `json:"api_keys_error,omitempty"`
}

// controller talks to the daemon of one directory over its Unix socket.
type controller struct {
	cfg   config.Config
	dirs  config.Dirs
	paths daemonPaths
	hc    *http.Client
}

func newController(cfg config.Config, dirs config.Dirs) *controller {
	p := pathsFor(cfg, dirs)
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", p.Socket)
	}}
	return &controller{cfg: cfg, dirs: dirs, paths: p, hc: &http.Client{Transport: tr, Timeout: 10 * time.Second}}
}

// running reports whether a daemon holds the directory's lock. Asking takes no lock, so it
// never gets in the way of a daemon that is starting.
func (c *controller) running() bool {
	_, held := lockHolder(c.paths.Lock)
	return held
}

// verifiedDaemon returns the pid of the daemon that runs for this directory, for a signal. The
// OS names the process that holds the lock; it must also be the process the state file
// describes, with the same start time. A file left by a daemon that was killed names a pid that
// may now be any program of the user's, and a daemon that is starting may not have replaced it
// yet: whatever cannot be proven is not signalled.
func (c *controller) verifiedDaemon() (int, error) {
	pid, _, err := c.verifiedIdentity()
	return pid, err
}

// verifiedIdentity is verifiedDaemon that also returns the daemon's start time (0 when
// unknown), so a signal can be pinned to that process instance where the OS allows it.
func (c *controller) verifiedIdentity() (int, uint64, error) {
	holder, held := lockHolder(c.paths.Lock)
	switch {
	case !held:
		return 0, 0, errors.New("no daemon holds this directory's lock")
	case holder <= 0:
		return 0, 0, errors.New("the system does not say which process holds the daemon lock")
	case holder == os.Getpid():
		return 0, 0, errors.New("the daemon lock is held by this process")
	}
	st, err := readState(c.paths.State)
	if err != nil {
		return 0, 0, fmt.Errorf("pid %d holds the daemon lock but has not recorded itself yet", holder)
	}
	if st.PID != holder {
		return 0, 0, fmt.Errorf("the state file names pid %d, but pid %d holds the daemon lock", st.PID, holder)
	}
	info, err := proc.Info(holder)
	if err != nil {
		return 0, 0, fmt.Errorf("pid %d: %v", holder, err)
	}
	// The start time decides when both are known: a pid is never reused with the same one. The
	// executable is compared only without it, since an upgrade replaces the file a daemon that
	// is still running was started from.
	if st.Start != 0 && info.Start != 0 {
		if st.Start != info.Start {
			return 0, 0, fmt.Errorf("pid %d is not the process the state file describes", holder)
		}
	} else if st.Exe != "" && info.Exe != "" && filepath.Clean(st.Exe) != filepath.Clean(info.Exe) {
		return 0, 0, fmt.Errorf("pid %d is not the process the state file describes", holder)
	}
	if info.Start != 0 {
		return holder, info.Start, nil
	}
	return holder, st.Start, nil
}

// sameDaemon checks that the daemon answering on the socket is the one holding this
// directory's lock, so `start` never reports another program, or a daemon of another
// directory configured with the same socket, as this directory's daemon.
func (c *controller) sameDaemon(h health) error {
	holder, held := lockHolder(c.paths.Lock)
	switch {
	case !held:
		return fmt.Errorf("pid %d answers on %s but holds no daemon lock for this directory", h.PID, c.paths.Socket)
	case holder > 0 && holder != h.PID:
		return fmt.Errorf("pid %d answers on %s, but pid %d holds this directory's daemon lock", h.PID, c.paths.Socket, holder)
	}
	return nil
}

// request sends one request over the socket with a token. The host name is a placeholder: the
// socket is the address.
func (c *controller) request(ctx context.Context, method, path, token string) (*http.Response, error) {
	hr, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, nil)
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	return c.hc.Do(hr)
}

// health asks the daemon who it is, with the agent token from the config or its file.
func (c *controller) health(ctx context.Context) (health, error) {
	var h health
	tok, err := tokenFor(c.cfg.Server.APIToken, c.paths.AgentTokenFile, "server.api_token_file", false, false)
	if err != nil {
		return h, err
	}
	res, err := c.request(ctx, http.MethodGet, "/v1/health", tok)
	if err != nil {
		return h, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return h, fmt.Errorf("the daemon answered %s (%s)", res.Status, res.Header.Get("X-Reya-Error"))
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&h); err != nil || h.Service != "reya-browser" {
		return h, errors.New("the socket does not answer as reya-browser")
	}
	return h, nil
}

// tokenSource says where a token comes from, never what it is.
func tokenSource(file, key string) string {
	if file == "" {
		return "from " + key + " (config)"
	}
	return file
}

func (c *controller) printWhere(w io.Writer, h health) {
	fmt.Fprintf(w, "reya-browser daemon %s is running (pid %d)\n", h.Version, h.PID)
	tcp := false
	for _, l := range h.Listeners {
		switch l.Network {
		case "unix":
			fmt.Fprintf(w, "  socket          %s\n", l.Address)
		default:
			tcp = true
			fmt.Fprintf(w, "  http            http://%s\n", l.Address)
		}
	}
	if !tcp {
		// The daemon starts without its TCP listener only when the port was in use.
		fmt.Fprintf(w, "  http            not listening: port %d was in use, so only the socket serves (see the log)\n", c.cfg.Server.Port)
	}
	fmt.Fprintf(w, "  agent token     %s\n", tokenSource(c.paths.AgentTokenFile, "server.api_token"))
	fmt.Fprintf(w, "  operator token  %s\n", tokenSource(c.paths.OperatorTokenFile, "server.operator_token"))
	fmt.Fprintf(w, "  log             %s\n", c.paths.Log)
}

// ---- start ----

// spawned is a daemon that `start` started.
type spawned struct {
	// exited receives the daemon's exit; an error with an ExitCode method gives its code.
	exited <-chan error
	// stop asks the daemon to stop, or with kill ends it at once.
	stop func(kill bool)
}

// spawner starts a daemon in the background.
type spawner func(c *controller) (spawned, error)

// spawnProcess runs `reya-browser daemon` detached from this terminal: its own session, stdin
// from /dev/null, output appended to the daemon log.
func spawnProcess(c *controller) (spawned, error) {
	exe, err := os.Executable()
	if err != nil {
		return spawned{}, err
	}
	logf, err := openLogFile(c.paths.Log)
	if err != nil {
		return spawned{}, fmt.Errorf("daemon log: %w", err)
	}
	defer logf.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return spawned{}, err
	}
	defer devnull.Close()
	cmd := exec.Command(exe, "daemon")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return spawned{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// The child is this process's own and is signalled through its handle, which refuses once
	// it has been reaped: the pid cannot have passed to another program.
	stop := func(kill bool) {
		if kill || goruntime.GOOS == "windows" { // no signal asks a detached process to stop there
			_ = cmd.Process.Kill()
		} else {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	return spawned{exited: exited, stop: stop}, nil
}

// spawnedStopGrace is how long `start` gives a daemon it gave up on to stop before killing it.
const spawnedStopGrace = 15 * time.Second

// stopSpawned stops a daemon `start` spawned and gave up on, and waits until it has exited, so
// the failure `start` reports is true: nothing keeps coming up in the background.
func stopSpawned(sp spawned, stderr io.Writer) {
	sp.stop(false)
	select {
	case <-sp.exited:
		return
	case <-time.After(spawnedStopGrace):
	}
	sp.stop(true)
	select {
	case <-sp.exited:
	case <-time.After(5 * time.Second):
		fmt.Fprintln(stderr, "reya-browser start: the daemon it started did not exit when killed")
	}
}

// exitCode is the exit code an exit error carries, 0 for none and -1 when it carries none.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return -1
}

func runStart(args []string, stdout, stderr io.Writer) int {
	return startWith(args, stdout, stderr, spawnProcess)
}

func startWith(args []string, stdout, stderr io.Writer, spawn spawner) int {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Duration("timeout", 10*time.Second, "how long to wait for the daemon to answer")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: reya-browser start [flags]

Start the background service (reya-browser daemon) detached from this terminal, wait until it
answers, and print where it listens and where its tokens are. Token values are never printed.

Exit codes: 0 running (started now or already), 1 it did not come up (the end of its log is
printed), 2 usage error.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return ctlExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser start: unexpected argument %q\n", fs.Arg(0))
		return ctlExitUsage
	}
	loaded, dirs, code := loadForService("start", stderr)
	if code != 0 {
		return code
	}
	c := newController(loaded.Config, dirs)
	if c.running() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if h, err := c.health(ctx); err == nil {
			if err := c.sameDaemon(h); err != nil {
				fmt.Fprintln(stderr, "reya-browser start:", err)
				return ctlExitFailed
			}
			fmt.Fprintln(stdout, "already running")
			c.printWhere(stdout, h)
			return 0
		}
		// A daemon holds the lock but does not answer yet: it may be starting.
	}
	sp, err := spawn(c)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser start:", err)
		return ctlExitFailed
	}
	// ours is true while the daemon coming up is the one spawned here; it turns false when that
	// one found another daemon starting (a concurrent start), which is then waited for instead.
	ours, exited := true, sp.exited
	deadline := time.Now().Add(*wait)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	var last error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		h, err := c.health(ctx)
		cancel()
		if err == nil {
			err = c.sameDaemon(h)
		}
		if err == nil {
			if !ours {
				fmt.Fprintln(stdout, "already running")
			}
			c.printWhere(stdout, h)
			return 0
		}
		last = err
		select {
		case err := <-exited:
			if exitCode(err) == daemonExitRunning {
				ours, exited = false, nil
				continue
			}
			fmt.Fprintf(stderr, "reya-browser start: the daemon exited (%v)\n", exitText(err))
			printLogTail(stderr, c.paths.Log, 6)
			return ctlExitFailed
		case <-tick.C:
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(stderr, "reya-browser start: the daemon did not answer within %s: %v\n", *wait, last)
			if ours {
				stopSpawned(sp, stderr)
				fmt.Fprintln(stderr, "reya-browser start: the daemon it started was stopped")
			}
			printLogTail(stderr, c.paths.Log, 6)
			return ctlExitFailed
		}
	}
}

func exitText(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// printLogTail prints the last n lines of the daemon log. The log never holds a token or a
// secret value, so it is safe to show.
func printLogTail(w io.Writer, path string, n int) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(io.LimitReader(f, 16<<20))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(w, "last lines of %s:\n", path)
	for _, l := range lines {
		fmt.Fprintln(w, "  "+l)
	}
}

// ---- stop ----

func runStop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Duration("timeout", 2*stopGrace+10*time.Second, "how long to wait for the daemon to stop")
	force := fs.Bool("force", false, "kill the daemon if it has not stopped within the timeout")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: reya-browser stop [flags]

Ask the background service to stop (with the operator token) and wait until it has: running
calls finish, then every session closes. With --force a daemon that has not stopped within the
timeout, or that does not answer, is killed; its browsers are ended at the next start. Only the
process that holds this directory's daemon lock, and is the one its state file describes, is
ever signalled.

Exit codes: 0 stopped (or was not running), 1 it is still running, 2 usage error.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return ctlExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser stop: unexpected argument %q\n", fs.Arg(0))
		return ctlExitUsage
	}
	loaded, dirs, code := loadForService("stop", stderr)
	if code != 0 {
		return code
	}
	c := newController(loaded.Config, dirs)
	if !c.running() {
		fmt.Fprintln(stdout, "not running")
		return 0
	}
	// signal sends a signal only to a daemon proven to be this directory's (verifiedDaemon).
	signal := func(kill bool) (int, bool) {
		pid, start, err := c.verifiedIdentity()
		if err == nil {
			err = signalProcess(pid, start, kill)
		}
		if err != nil {
			if !c.running() {
				return 0, true // it stopped meanwhile
			}
			fmt.Fprintln(stderr, "reya-browser stop: the daemon cannot be signalled safely:", err)
			return 0, false
		}
		return pid, true
	}
	if err := c.askToStop(); err != nil {
		fmt.Fprintln(stderr, "reya-browser stop: the daemon did not take the request:", err)
		if !*force {
			return ctlExitFailed
		}
		// SIGTERM stops it as gracefully as the request would have.
		if _, ok := signal(false); !ok {
			return ctlExitFailed
		}
	}
	if c.waitStopped(*wait) {
		fmt.Fprintln(stdout, "stopped")
		return 0
	}
	if !*force {
		fmt.Fprintf(stderr, "reya-browser stop: the daemon is still running after %s; run `reya-browser stop --force` to kill it\n", *wait)
		return ctlExitFailed
	}
	pid, ok := signal(true)
	switch {
	case !ok:
		return ctlExitFailed
	case pid == 0:
		fmt.Fprintln(stdout, "stopped")
		return 0
	}
	if c.waitStopped(10 * time.Second) {
		fmt.Fprintf(stdout, "killed (pid %d); its browsers are ended at the next start\n", pid)
		return 0
	}
	fmt.Fprintf(stderr, "reya-browser stop: pid %d still holds the lock\n", pid)
	return ctlExitFailed
}

// askToStop sends the operator's shutdown request.
func (c *controller) askToStop() error {
	tok, err := tokenFor(c.cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.request(ctx, http.MethodPost, "/v1/admin/shutdown", tok)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the daemon answered %s (%s)", res.Status, res.Header.Get("X-Reya-Error"))
	}
	return nil
}

// waitStopped waits until no process holds the directory's lock. The daemon releases it last,
// after its sessions closed.
func (c *controller) waitStopped(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for c.running() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// ---- status ----

func runStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print the status as JSON")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: reya-browser status [flags]

Say whether the background service runs for this data directory, and if so its pid, version,
listeners, uptime and session count.

Exit codes: 0 running and answering, 1 running but not answering (or the token is unreadable),
2 usage error, 3 not running.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return ctlExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser status: unexpected argument %q\n", fs.Arg(0))
		return ctlExitUsage
	}
	loaded, dirs, code := loadForService("status", stderr)
	if code != 0 {
		return code
	}
	c := newController(loaded.Config, dirs)
	type report struct {
		Running   bool    `json:"running"`
		Answering bool    `json:"answering"`
		Error     string  `json:"error,omitempty"`
		Health    *health `json:"health,omitempty"`
		Socket    string  `json:"socket"`
		Log       string  `json:"log"`
		// Displays are the virtual displays the service runs.
		Displays []display.Status `json:"displays,omitempty"`
		// Pool is the service's warm pool, when it has one.
		Pool *session.PoolStatus `json:"pool,omitempty"`
		// BinaryVersion is this binary's version; the service may still run another one.
		BinaryVersion string `json:"binary_version"`
		// Update is the daily update check's news, when a newer release is available.
		Update string `json:"update,omitempty"`
		// Nodes are a front's nodes (reya-browser node), as its operator sees them.
		Nodes []cluster.NodeStatus `json:"nodes,omitempty"`
	}
	rep := report{Running: c.running(), Socket: c.paths.Socket, Log: c.paths.Log, BinaryVersion: version,
		Update: updateStatusLine(loaded.Config, dirs)}
	if rep.Running {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		h, err := c.health(ctx)
		cancel()
		if err != nil {
			rep.Error = err.Error()
		} else {
			rep.Answering, rep.Health = true, &h
			if st, ok := session.ReadPoolStatus(dirs.Run); ok && st.PID == h.PID {
				rep.Pool = &st
			}
		}
		rep.Displays, _ = display.ReadStatus(runtime.DisplayDir(dirs))
		if rep.Answering {
			rep.Nodes, _, _ = frontHealth(loaded.Config, dirs)
		}
	}
	if *jsonOut {
		b, _ := json.Marshal(rep)
		fmt.Fprintln(stdout, string(b))
	} else {
		switch {
		case !rep.Running:
			fmt.Fprintln(stdout, "not running")
		case !rep.Answering:
			pid := ""
			if holder, _ := lockHolder(c.paths.Lock); holder > 0 {
				pid = fmt.Sprintf(" (pid %d)", holder)
			}
			fmt.Fprintf(stdout, "running%s but not answering: %s\n", pid, rep.Error)
		default:
			h := *rep.Health
			c.printWhere(stdout, h)
			fmt.Fprintf(stdout, "  uptime          %s\n", (time.Duration(h.UptimeS) * time.Second).String())
			if h.Version != version {
				fmt.Fprintf(stdout, "  binary          version %s differs from the running service's %s: restart the service (stop, then start) to run it\n", version, h.Version)
			}
			if h.Sessions != nil {
				fmt.Fprintf(stdout, "  sessions        %d\n", *h.Sessions)
			}
			if h.KeysError != "" {
				fmt.Fprintf(stdout, "  API keys        REFUSED: %s\n", h.KeysError)
			}
			if rep.Pool != nil {
				fmt.Fprintf(stdout, "  warm pool       %s\n", poolLine(*rep.Pool))
			}
			for _, d := range rep.Displays {
				kind := "own"
				if d.Shared {
					kind = "shared"
				}
				fmt.Fprintf(stdout, "  display         %s (Xvfb pid %d, %sx%d, %s; sessions %s)\n", d.Display, d.PID, d.Size, d.Depth, kind,
					cmp.Or(strings.Join(d.Sessions, ", "), "none"))
			}
			for _, n := range rep.Nodes {
				fmt.Fprintf(stdout, "  node            %s %s (%d session(s) from here; reya-browser node list)\n", n.Name, cluster.Clean(n.State, 40), n.Sessions)
			}
		}
		if rep.Update != "" {
			fmt.Fprintf(stdout, "update: %s\n", rep.Update)
		}
	}
	switch {
	case !rep.Running:
		return ctlExitNotRunning
	case !rep.Answering:
		return ctlExitFailed
	}
	return 0
}
