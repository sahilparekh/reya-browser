package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Exit codes of `daemon`.
const (
	daemonExitFailed  = 1 // could not start, or stopped on an error
	daemonExitUsage   = 2
	daemonExitRunning = 3 // another daemon already serves this directory
)

// stopGrace bounds each step of a graceful stop: draining the API, then closing the sessions.
const stopGrace = 30 * time.Second

// daemonPaths are where a daemon keeps its files. A token file is empty when the token is a
// config value.
type daemonPaths struct {
	Socket, Lock, State, Log          string
	AgentTokenFile, OperatorTokenFile string
	// defaultTokens is true for token files the daemon may create on first start.
	defaultAgent, defaultOperator bool
}

func pathsFor(cfg config.Config, dirs config.Dirs) daemonPaths {
	p := daemonPaths{
		Socket: cfg.Server.Socket,
		Lock:   filepath.Join(dirs.Run, "daemon.lock"),
		State:  filepath.Join(dirs.Run, "daemon.json"),
		Log:    filepath.Join(dirs.Logs, "daemon.log"),
	}
	if p.Socket == "" {
		p.Socket = filepath.Join(dirs.Run, "rb.sock")
	}
	if cfg.Server.APIToken == "" {
		p.AgentTokenFile, p.defaultAgent = cfg.Server.APITokenFile, cfg.Server.APITokenFile == ""
		if p.defaultAgent {
			p.AgentTokenFile = filepath.Join(dirs.Data, "api-token")
		}
	}
	if cfg.Server.OperatorToken == "" {
		p.OperatorTokenFile, p.defaultOperator = cfg.Server.OperatorTokenFile, cfg.Server.OperatorTokenFile == ""
		if p.defaultOperator {
			p.OperatorTokenFile = filepath.Join(dirs.Data, "operator-token")
		}
	}
	return p
}

// tokenFor returns a token: the config value, or the token file's content. With create, a
// missing default file gets a new random token; a file the user named must exist.
func tokenFor(value config.Secret, file, key string, isDefault, create bool) (string, error) {
	if v := value.Reveal(); v != "" {
		return v, nil
	}
	tok, err := httpapi.ReadTokenFile(file)
	if err == nil {
		return tok, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if !create || !isDefault {
		return "", fmt.Errorf("%s: the token file %s does not exist", key, file)
	}
	if tok, err = httpapi.NewToken(); err != nil {
		return "", err
	}
	if err := httpapi.WriteTokenFile(file, tok); err != nil {
		return "", err
	}
	return tok, nil
}

func (p daemonPaths) tokens(cfg config.Config, create bool) (agentTok, operatorTok string, err error) {
	if agentTok, err = tokenFor(cfg.Server.APIToken, p.AgentTokenFile, "server.api_token_file", p.defaultAgent, create); err != nil {
		return "", "", err
	}
	if operatorTok, err = tokenFor(cfg.Server.OperatorToken, p.OperatorTokenFile, "server.operator_token_file", p.defaultOperator, create); err != nil {
		return "", "", err
	}
	return agentTok, operatorTok, nil
}

// daemonState is what a running daemon records in its run directory for `status` and `stop`.
// It never holds a token. Start and Exe identify the process instance, so a pid that was
// reused by another program after the daemon died is not mistaken for it.
type daemonState struct {
	PID     int       `json:"pid"`
	Start   uint64    `json:"start,omitempty"`
	Exe     string    `json:"exe,omitempty"`
	Version string    `json:"version"`
	Socket  string    `json:"socket"`
	HTTP    string    `json:"http,omitempty"`
	Started time.Time `json:"started"`
}

func writeState(path string, st daemonState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".daemon-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func readState(path string) (daemonState, error) {
	var st daemonState
	b, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// runDaemon is `reya-browser daemon`: the background service in the foreground.
func runDaemon(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logFile := fs.String("log-file", "", "write diagnostics to this file instead of stderr")
	verbose := fs.Bool("verbose", false, "log debug details")
	okIfRunning := fs.Bool("exit-ok-if-running", false, "exit 0 instead of 3 when another daemon already serves this directory (for service managers that restart any failed job)")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: reya-browser daemon [flags]

Run the background service in the foreground: the browser engine and the HTTP API, on a Unix
socket in the run directory and on server.bind:server.port. One daemon serves a data directory;
SIGINT or SIGTERM stops it gracefully, and a second one stops it at once. Use
`+"`reya-browser start`"+` to run it in the background.

Exit codes: 0 stopped, 1 could not start or failed, 2 usage error, 3 another daemon is running.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return daemonExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser daemon: unexpected argument %q\n", fs.Arg(0))
		return daemonExitUsage
	}
	loaded, dirs, code := loadForService("daemon", stderr)
	if code != 0 {
		return code
	}
	logOut := stderr
	if *logFile != "" {
		f, err := openLogFile(*logFile)
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser daemon: log file:", err)
			return daemonExitFailed
		}
		defer f.Close()
		logOut = f
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: level}))

	// The first SIGINT or SIGTERM stops the daemon gracefully; a second one, from an operator
	// who will not wait, cancels the running calls and cuts the sessions' close short.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force, forceNow := context.WithCancel(context.Background())
	defer forceNow()
	go func() {
		select {
		case <-sigs:
		case <-force.Done():
			return
		}
		cancel()
		select {
		case <-sigs:
			log.Warn("a second signal: stopping now")
			forceNow()
		case <-force.Done():
		}
	}()
	code = serveDaemon(ctx, daemonSetup{Config: loaded.Config, Dirs: dirs, Log: log, Force: force, Started: scrubSecretEnv}, stderr)
	if code == daemonExitRunning && *okIfRunning {
		log.Info("not starting: another daemon already serves this directory; exiting 0 (--exit-ok-if-running)")
		return 0
	}
	return code
}

// scrubSecretEnv removes our token, key and password variables from this process's
// environment once the service has read them. Programs the daemon starts never get them (the
// launcher filters them too), and nothing that can read this process's environment later finds
// them. Variables that name a file hold a path, not a secret, and stay.
func scrubSecretEnv() {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if launcher.IsSecretEnv(name) && !strings.HasSuffix(strings.ToUpper(name), "_FILE") {
			_ = os.Unsetenv(name)
		}
	}
}

// openLogFile opens the daemon log for appending. It refuses a symlink or anything but a
// regular file, and makes a file that already existed private: the log names sessions, pages
// and profiles.
func openLogFile(path string) (*os.File, error) {
	if goruntime.GOOS == "windows" {
		// No O_NOFOLLOW there: refuse a link before opening.
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing %s: it is a symlink", path)
		}
	}
	f, err := osperm.OpenAppendPrivate(path) // created private; a final link is refused (ELOOP)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("refusing %s: it is a symlink", path)
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("refusing %s: it is not a regular file", path)
	}
	if err == nil && osperm.NeedsRestrict(path, fi, 0o600) {
		err = osperm.RestrictFile(f, 0o600)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// loadForService loads the config (printing its warnings) and makes sure the directories exist.
func loadForService(cmd string, stderr io.Writer) (*config.Loaded, config.Dirs, int) {
	loaded, err := config.LoadDefault()
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return nil, config.Dirs{}, daemonExitFailed
	}
	for _, w := range loaded.Warnings {
		fmt.Fprintf(stderr, "reya-browser %s: warning: %s\n", cmd, w)
	}
	dirs, err := config.ResolveDirs()
	if err == nil {
		err = dirs.Ensure()
	}
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return nil, config.Dirs{}, daemonExitFailed
	}
	return loaded, dirs, 0
}

// daemonSetup is what serveDaemon needs; tests fill it with a test browser and directories.
type daemonSetup struct {
	Config  config.Config
	Dirs    config.Dirs
	Log     *slog.Logger
	Runtime func(*runtime.Options)
	// Force, when it ends, makes a stop that is under way prompt: running calls are cancelled
	// and the sessions get forcedClose to close. Nil never ends.
	Force context.Context
	// Started, when set, runs once the service has read its configuration and secrets.
	Started func()
}

// forcedClose bounds closing the sessions once a stop is forced.
const forcedClose = 5 * time.Second

// stopContext is the bound of one stop step: d, cut to after once force ends.
func stopContext(force context.Context, d, after time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	var mu sync.Mutex
	var timer *time.Timer
	stop := context.AfterFunc(force, func() {
		mu.Lock()
		defer mu.Unlock()
		timer = time.AfterFunc(after, cancel)
	})
	return ctx, func() {
		stop()
		mu.Lock()
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}
}

// serveDaemon runs the service until ctx ends, an operator asks it to stop or it has been idle
// for server.idle_exit, then stops it gracefully: the API drains first, then the engine closes
// its sessions. Failures are logged; stderr gets one line saying why the daemon did not start.
func serveDaemon(ctx context.Context, s daemonSetup, stderr io.Writer) int {
	fail := func(code int, format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		s.Log.Error(msg)
		fmt.Fprintln(stderr, "reya-browser daemon:", msg)
		return code
	}
	force := s.Force
	if force == nil {
		force = context.Background()
	}
	p := pathsFor(s.Config, s.Dirs)
	// One daemon per directory: the lock lives as long as this process, and the OS drops it if
	// the process dies, so it is never stale.
	lock, held, holder, err := acquireDaemonLock(p.Lock)
	if err != nil {
		return fail(daemonExitFailed, "daemon lock: %v", err)
	}
	if held {
		who := ""
		if holder > 0 && holder != os.Getpid() {
			who = fmt.Sprintf(" (pid %d)", holder)
		}
		return fail(daemonExitRunning, "another daemon is already running for %s%s", s.Dirs.Data, who)
	}
	defer lock.Unlock()
	// Record this process at once, over whatever a daemon that was killed left behind: `stop`
	// signals only the process that both holds the lock and is the one this file describes.
	st := daemonState{PID: os.Getpid(), Version: version, Socket: p.Socket, Started: time.Now().UTC()}
	if me, err := proc.Info(st.PID); err == nil {
		st.Start, st.Exe = me.Start, me.Exe
	}
	if err := writeState(p.State, st); err != nil {
		// A file left by an earlier daemon would name another process: better none at all.
		_ = os.Remove(p.State)
		s.Log.Warn("the daemon state file could not be written", "err", err)
	}
	defer os.Remove(p.State)

	if err := s.Config.Server.CheckListen(); err != nil {
		return fail(daemonExitFailed, "%v", err)
	}
	agentTok, operatorTok, err := p.tokens(s.Config, true)
	if err != nil {
		return fail(daemonExitFailed, "API tokens: %v", err)
	}

	ro := runtime.Options{Config: s.Config, Dirs: s.Dirs, Version: version, Logger: s.Log, SweepOrphans: true, WarmPool: true}
	if s.Runtime != nil {
		s.Runtime(&ro)
	}
	svc, err := runtime.New(ctx, ro)
	if err != nil {
		return fail(daemonExitFailed, "the browser service could not start: %v", err)
	}
	defer func() {
		cctx, cancel := stopContext(force, stopGrace, forcedClose)
		defer cancel()
		svc.Close(cctx)
		s.Log.Info("the browser service stopped")
	}()
	if s.Started != nil {
		s.Started()
	}
	tools.SetInternalErrorHook(func(ref string, cause error) {
		s.Log.Error("internal error", "ref", ref, "err", svc.Mask(cause.Error()))
	})
	defer tools.SetInternalErrorHook(nil)

	remote, err := remoteSetup(s.Config, s.Dirs, s.Log)
	if err != nil {
		return fail(daemonExitFailed, "%v", err)
	}
	router, err := startCluster(s.Config, s.Dirs, svc, remote.keys, s.Log)
	if err != nil {
		return fail(daemonExitFailed, "nodes: %v", err)
	}
	defer closeCluster(router)
	stopAsked := make(chan struct{})
	var once sync.Once
	ho := httpapi.Options{
		AgentToken: agentTok, OperatorToken: operatorTok, Version: version, Logger: s.Log,
		OnShutdown: func() { once.Do(func() { close(stopAsked) }) },
		StopIfIdle: svc.StopIfIdle,
		Keys:       remote.keys,
	}
	if router != nil {
		ho.Cluster = router
	}
	srv, err := httpapi.ForAgent(withCluster(agent.New(svc), router), ho)
	if err != nil {
		return fail(daemonExitFailed, "%v", err)
	}
	defer srv.Close()

	ul, err := httpapi.ListenUnix(p.Socket)
	if err != nil {
		hint := ""
		if s.Config.Server.Socket == "" {
			hint = "; set server.socket to another path if the run directory cannot hold it"
		}
		return fail(daemonExitFailed, "%v%s", err, hint)
	}
	listeners := []net.Listener{ul}
	// The config stores an IPv6 bind without brackets; JoinHostPort adds them.
	bind := strings.TrimSuffix(strings.TrimPrefix(s.Config.Server.Bind, "["), "]")
	addr := net.JoinHostPort(bind, strconv.Itoa(s.Config.Server.Port))
	listen := httpapi.Listen
	if !config.IsLoopback(bind) {
		// CheckListen passed: allow_remote is on and both tokens were set by the user.
		listen = httpapi.ListenRemote
		s.Log.Warn("the API listens beyond this machine (server.allow_remote)", "addr", addr)
	}
	switch tl, err := listen(addr); {
	case err == nil:
		if tl, err = remote.wrap(tl, s.Config.Server); err != nil {
			_ = ul.Close()
			return fail(daemonExitFailed, "%v", err)
		}
		listeners = append(listeners, tl)
		st.HTTP = tl.Addr().String()
	case errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, errAddrInUseOS):
		// Another program holds the port, perhaps for a moment. The socket still serves, and
		// `start` and `status` say the TCP API is not listening.
		s.Log.Warn("the TCP listener is off: the port is in use; the API serves on the socket only", "addr", addr, "err", err)
	default:
		_ = ul.Close()
		return fail(daemonExitFailed, "the API cannot listen on %s: %v", addr, err)
	}
	// Nothing is answered until the daemon is completely up: the state file names every
	// listener, and the API has registered every listener (health lists them). A client whose
	// connection is already queued waits that long, so whoever sees the daemon answer (start,
	// status) never gets a half-written view.
	if err := writeState(p.State, st); err != nil {
		s.Log.Warn("the daemon state file could not be written", "err", err)
	}
	served := serveAll(srv, listeners)
	s.Log.Info("reya-browser daemon serving", "pid", st.PID, "version", version, "socket", st.Socket, "http", st.HTTP)
	// The daily notify-only update check: it records the newest release for status and doctor.
	uctx, stopCheck := context.WithCancel(ctx)
	defer stopCheck()
	startUpdateCheck(uctx, s.Config, s.Dirs, s.Log)

	code := daemonWait(ctx, s, svc, srv, stopAsked, served)
	sctx, cancel := stopContext(force, stopGrace, 0)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		s.Log.Warn("calls were still running when the API stopped", "err", err)
	}
	return code
}

// serveAll serves the API on every listener and returns once all of them are registered with
// it; only then does any of them accept a connection. A listener that stopped serving reports
// on the returned channel.
func serveAll(srv *httpapi.Server, listeners []net.Listener) <-chan error {
	ready := make(chan struct{})
	served := make(chan error, len(listeners))
	gates := make([]*gatedListener, len(listeners))
	for i, l := range listeners {
		g := &gatedListener{Listener: l, ready: ready, waiting: make(chan struct{}), closed: make(chan struct{})}
		gates[i] = g
		go func() { served <- srv.Serve(g) }()
	}
	defer close(ready)
	for _, g := range gates {
		select {
		case <-g.waiting:
		case err := <-served:
			served <- err // for the daemon's wait to report; the channel has room for it
			return served
		}
	}
	return served
}

// gatedListener holds back its accepts until ready is closed. The API registers a listener
// before its first Accept, so that first call says the listener is registered.
type gatedListener struct {
	net.Listener
	ready     <-chan struct{}
	waiting   chan struct{} // closed at the first Accept
	closed    chan struct{}
	waitOnce  sync.Once
	closeOnce sync.Once
}

func (g *gatedListener) Accept() (net.Conn, error) {
	g.waitOnce.Do(func() { close(g.waiting) })
	select {
	case <-g.ready:
	case <-g.closed:
		return nil, net.ErrClosed
	}
	return g.Listener.Accept()
}

func (g *gatedListener) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.Listener.Close()
}

// daemonWait blocks until the daemon should stop and returns its exit code.
func daemonWait(ctx context.Context, s daemonSetup, svc *runtime.Service, srv *httpapi.Server, stopAsked <-chan struct{}, served <-chan error) int {
	idle := s.Config.Server.IdleExit.Std()
	var check <-chan time.Time
	if idle > 0 {
		t := time.NewTicker(max(min(idle/4, 30*time.Second), 10*time.Millisecond))
		defer t.Stop()
		check = t.C
	}
	quiet := time.Now()
	for {
		select {
		case <-ctx.Done():
			s.Log.Info("stopping on a signal")
			return 0
		case <-stopAsked:
			s.Log.Info("stopping at an operator's request")
			return 0
		case err := <-served:
			s.Log.Error("the API stopped serving", "err", err)
			return daemonExitFailed
		case <-check:
			// No client known to the API, no call or event stream, and no session: nobody is
			// using the service.
			if srv.Busy() || len(svc.Manager().List(daemonCaller).Sessions) > 0 {
				quiet = time.Now()
			} else if time.Since(quiet) >= idle {
				s.Log.Info("stopping: idle for server.idle_exit", "idle_exit", idle.String())
				return 0
			}
		}
	}
}

// daemonCaller lists sessions for the idle check; as an operator it sees all of them.
var daemonCaller = session.Caller{Owner: "daemon", Human: true}
