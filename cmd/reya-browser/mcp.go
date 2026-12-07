package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// runMCP serves MCP on stdin and stdout until the client closes stdin or a signal arrives.
// stdout carries only protocol messages; diagnostics go to stderr or the log file.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	toolList := fs.String("tools", "", `tools to expose: "all" or a comma-separated list`)
	prefix := fs.String("tool-prefix", "", "prefix for every tool name, for clients that do not namespace tools")
	structured := fs.Bool("structured", false, "add the JSON result as structured content")
	maxTokens := fs.Int("max-tokens", 0, "default cap on returned page text, in tokens")
	headless := fs.Bool("headless", false, "start sessions without a window")
	headed := fs.Bool("headed", false, "start sessions with a window")
	logFile := fs.String("log-file", "", "write diagnostics to this file instead of stderr")
	verbose := fs.Bool("verbose", false, "log debug details")
	secretsFile := fs.String("secrets-file", "", "hand over secrets from this JSON file (needs secrets.source host or vault+host)")
	secretsFD := fs.Int("secrets-fd", -1, "hand over secrets read from this inherited file descriptor, then closed")
	useService := fs.Bool("service", false, "send every call to the background service instead of running a browser engine here (sets mcp.backend to service)")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: reya-browser mcp [flags]\n\nServe the browser tools over MCP on stdin/stdout.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser mcp: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *headless && *headed {
		fmt.Fprintln(stderr, "reya-browser mcp: --headless and --headed contradict each other")
		return 2
	}

	var flags []config.Flag
	if *toolList != "" {
		flags = append(flags, config.Flag{Key: "mcp.tools", Value: *toolList, Name: "--tools"})
	}
	if *prefix != "" {
		flags = append(flags, config.Flag{Key: "mcp.tool_prefix", Value: *prefix, Name: "--tool-prefix"})
	}
	if *structured {
		flags = append(flags, config.Flag{Key: "mcp.structured", Value: "true", Name: "--structured"})
	}
	maxSet := false
	fs.Visit(func(f *flag.Flag) { maxSet = maxSet || f.Name == "max-tokens" })
	if maxSet && *maxTokens <= 0 {
		fmt.Fprintln(stderr, "reya-browser mcp: --max-tokens must be a positive number")
		return 2
	}
	if maxSet {
		flags = append(flags, config.Flag{Key: "mcp.max_tokens", Value: strconv.Itoa(*maxTokens), Name: "--max-tokens"})
	}
	if *headless || *headed {
		flags = append(flags, config.Flag{Key: "browser.headless", Value: strconv.FormatBool(*headless),
			Name: map[bool]string{true: "--headless", false: "--headed"}[*headless]})
	}
	if *useService {
		flags = append(flags, config.Flag{Key: "mcp.backend", Value: "service", Name: "--service"})
	}
	loaded, err := config.LoadDefault(flags...)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser mcp:", err)
		return 1
	}
	for _, w := range loaded.Warnings {
		fmt.Fprintln(stderr, "reya-browser mcp: warning:", w)
	}
	if loaded.Config.MCP.Backend == "service" {
		// These set up the engine of this process; with the service there is none here.
		var own []string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "headless", "headed", "max-tokens", "secrets-file", "secrets-fd":
				own = append(own, "--"+f.Name)
			}
		})
		if len(own) > 0 {
			fmt.Fprintf(stderr, "reya-browser mcp: %s only applies to a browser engine of its own, and with the background service (mcp.backend = \"service\") there is none here.\n", strings.Join(own, ", "))
			fmt.Fprint(stderr, mcpServiceFlagsNote)
			return 2
		}
	}
	// The tool filter and prefix are checked before anything starts.
	if _, err := mcp.CheckTools(tools.Default(), loaded.Config.MCP.Tools, loaded.Config.MCP.ToolPrefix); err != nil {
		fmt.Fprintln(stderr, "reya-browser mcp:", err)
		return 1
	}
	dirs, err := config.ResolveDirs()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser mcp:", err)
		return 1
	}
	if err := dirs.Ensure(); err != nil {
		fmt.Fprintln(stderr, "reya-browser mcp:", err)
		return 1
	}

	logOut := stderr
	if *logFile != "" {
		f, err := openMCPLog(*logFile)
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser mcp: log file:", err)
			return 1
		}
		defer f.Close()
		logOut = f
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: level}))

	setup := mcpSetup{Config: loaded.Config, Dirs: dirs, Log: log}
	if loaded.Config.MCP.Backend == "service" {
		return runMCPFront(setup, stdin, stdout, stderr)
	}
	if *secretsFile != "" || *secretsFD >= 0 {
		data, err := readHostSecrets(*secretsFile, *secretsFD)
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser mcp:", err)
			return 1
		}
		setup.HostSecrets = data
	}

	if typedAt(stdin) {
		fmt.Fprint(stderr, mcpTerminalNote)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := serveMCP(ctx, setup, stdin, stdout)
	if code != 0 {
		fmt.Fprintln(stderr, "reya-browser mcp: stopped with an error; see the log")
	}
	return code
}

// mcpTerminalNote is shown when the command is started by hand in a terminal: the server is
// waiting for a client on its standard input, which looks like a hang to a person.
const mcpTerminalNote = `reya-browser mcp: waiting for an MCP client on standard input.

This server has no URL and no port: an MCP client starts this command itself and talks to it
over stdin and stdout. Do not keep it running here; add it to your clients instead. The easy way
finds the clients on this machine and adds it to each:

  reya-browser setup

Or add it to one client yourself, for example:

  Claude Code   claude mcp add reya-browser -- reya-browser mcp
  Codex         codex mcp add reya-browser -- reya-browser mcp
  Gemini CLI    gemini mcp add reya-browser reya-browser mcp
  Others        command "reya-browser", arguments ["mcp"] in the client's MCP settings

If the client cannot find the command, give it the full path of this program.

By default this server runs its own browsers, which end with the client. To let a person watch
and take over the agent's sessions (dashboard, live view, reya-browser session takeover), run
the tools on the background service instead: reya-browser start, then
reya-browser setup --service (the entry then runs reya-browser mcp --service).
More: https://github.com/sahilparekh/reya-browser/blob/main/docs/getting-started.md#connect-an-mcp-client

Press Ctrl+C to stop.
`

// typedAt reports whether r is a terminal a person types at, as opposed to a pipe from a client.
func typedAt(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// mcpSetup is what serveMCP needs; tests fill it with a test browser and directories.
type mcpSetup struct {
	Config  config.Config
	Dirs    config.Dirs
	Log     *slog.Logger
	Runtime func(*runtime.Options)
	// HostSecrets is a hand-over document of secrets for the host source; it is wiped after use.
	HostSecrets []byte
}

// readHostSecrets reads the secrets hand-over from a file (a regular file of this user that only
// they may read) or an inherited descriptor (3 or above), which it then closes: the descriptor
// is handed over, so nothing else in the process may use or close it.
func readHostSecrets(path string, fd int) ([]byte, error) {
	if path != "" && fd >= 0 {
		return nil, errors.New("give --secrets-file or --secrets-fd, not both")
	}
	var f *os.File
	if path != "" {
		var err error
		if f, err = openSecretsFile(path); err != nil {
			return nil, err
		}
	} else {
		if fd < 3 {
			return nil, fmt.Errorf("secrets fd %d is standard input, output or error; pass another descriptor", fd)
		}
		var err error
		if f, err = adoptSecretsFD(fd); err != nil {
			return nil, err
		}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, errors.New("the secrets hand-over could not be read")
	}
	return data, nil
}

// serveMCP runs the engine in this process and serves one MCP connection on r and w.
func serveMCP(ctx context.Context, s mcpSetup, r io.Reader, w io.Writer) int {
	ro := runtime.Options{Config: s.Config, Dirs: s.Dirs, Version: version, Logger: s.Log}
	if s.Runtime != nil {
		s.Runtime(&ro)
	}
	svc, err := runtime.New(ctx, ro)
	if err != nil {
		s.Log.Error("the browser service could not start", "err", err)
		return 1
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(cctx)
	}()
	var onInit func(context.Context, session.Caller)
	if len(s.HostSecrets) > 0 {
		grant, err := handOver(svc, s.HostSecrets, s.Log)
		clear(s.HostSecrets)
		if err != nil {
			s.Log.Error("secrets hand-over refused", "err", err)
			return 1
		}
		onInit = grant
	}
	tools.SetInternalErrorHook(func(ref string, cause error) {
		s.Log.Error("internal error", "ref", ref, "err", svc.Mask(cause.Error()))
	})
	defer tools.SetInternalErrorHook(nil)

	// A stdio MCP process runs its own engine and is never a front: nodes are the background
	// service's (reya-browser daemon), whose HTTP API agents use to reach them.
	ag := agent.New(svc)
	reg, err := ag.Registry()
	if err != nil {
		s.Log.Error("tool registry", "err", err)
		return 1
	}
	cfg := svc.Config().MCP
	srv, err := mcp.New(mcp.Options{
		Registry:     reg,
		Render:       func(r *tools.Result) string { return ag.Render(r, tools.ModeText) },
		RenderJSON:   func(r *tools.Result) string { return ag.Render(r, tools.ModeJSON) },
		Mask:         svc.Mask,
		WithCaller:   agent.WithCaller,
		OnDisconnect: ag.Disconnect,
		OnInitialize: onInit,
		Version:      version,
		Instructions: mcp.Instructions,
		Tools:        cfg.Tools,
		Prefix:       cfg.ToolPrefix,
		Structured:   cfg.Structured,
		Logger:       s.Log,
	})
	if err != nil {
		s.Log.Error("mcp server", "err", err)
		return 1
	}
	if err := srv.Serve(ctx, r, w); err != nil && !errors.Is(err, context.Canceled) {
		s.Log.Error("mcp connection", "err", err)
		return 1
	}
	return 0
}

// handOver checks host-supplied secrets and returns the hook that grants them to the agent of
// this connection when it initializes: they reach the sessions that agent holds, not every
// session of the process.
func handOver(svc *runtime.Service, data []byte, log *slog.Logger) (func(context.Context, session.Caller), error) {
	h := svc.HostSecrets()
	if h == nil {
		return nil, errors.New(`secrets were handed over, but secrets.source is not "host" or "vault+host"`)
	}
	list, err := runtime.ParseHostSecrets(data)
	if err != nil {
		return nil, err
	}
	wipe := func() {
		for i := range list {
			list[i].Value = ""
		}
	}
	if err := runtime.ValidateHostSecrets(list); err != nil {
		wipe()
		return nil, err
	}
	var once sync.Once
	return func(_ context.Context, c session.Caller) {
		once.Do(func() {
			defer wipe()
			if err := h.Grant(c.Owner, list); err != nil {
				log.Error("secrets hand-over refused", "err", err)
			}
		})
	}, nil
}

// openMCPLog opens the --log-file of `mcp` for appending, as carefully as the daemon opens its
// own: a symlink or anything but a regular file is refused, a new file is created private, and
// a file that already existed is made private (the log names sessions, pages and profiles).
func openMCPLog(path string) (*os.File, error) { return openLogFile(path) }
