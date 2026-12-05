package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/cli"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// cliTools is the tool registry the command line looks tools up in: the catalog with a stand-in
// bound to every tool that is built or has a built part, so a planned tool's built part (record)
// gets its served schema, flags and description, as over MCP and HTTP. Tools that are not built
// stay Planned and answer NOT_IMPLEMENTED.
func cliTools() *tools.Registry {
	h := map[string]tools.Handler{}
	for _, s := range tools.All() {
		if s.Servable() {
			h[s.Name] = tools.NotImplemented
		}
	}
	reg, err := tools.Default().Bind(h)
	if err != nil {
		return tools.Default()
	}
	return reg
}

// runTool runs one tool from the command line. Until the background service exists, the engine
// runs in this process: the session lives as long as the command, so several steps on one page
// go into one batch call.
func runTool(spec *tools.ToolSpec, words []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if spec.Planned {
		// Hidden from the help: say so without starting anything.
		_, o, _ := cli.Parse(spec, words, nil)
		mode := tools.ModeText
		if o.JSON {
			mode = tools.ModeJSON
		}
		_, err := tools.NotImplemented(context.Background(), &tools.Call{Tool: spec.Name})
		r := tools.ErrorResult(err)
		fmt.Fprintln(stdout, tools.Render(r, mode))
		return cli.ExitCode(r)
	}
	args, o, err := cli.Parse(spec, words, stdin)
	if o.Help {
		fmt.Fprint(stdout, cli.Usage(spec))
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", spec.Name, err)
		fmt.Fprintf(stderr, "Run `reya-browser %s --help` for its flags.\n", spec.Name)
		return 2
	}
	if err := spec.Validate(args); err != nil {
		r := tools.ErrorResult(err)
		mode := tools.ModeText
		if o.JSON {
			mode = tools.ModeJSON
		}
		fmt.Fprintln(stdout, tools.Render(r, mode))
		return cli.ExitCode(r)
	}

	var flags []config.Flag
	if o.Headless != nil {
		flags = append(flags, config.Flag{Key: "browser.headless", Value: strconv.FormatBool(*o.Headless),
			Name: map[bool]string{true: "--headless", false: "--headed"}[*o.Headless]})
	}
	loaded, err := config.LoadDefault(flags...)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 2
	}
	dirs, err := config.ResolveDirs()
	if err == nil {
		err = dirs.Ensure()
	}
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 3
	}
	level := slog.LevelWarn
	if v, _ := strconv.ParseBool(os.Getenv(config.VerboseEnv)); v {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return callTool(ctx, mcpSetup{Config: loaded.Config, Dirs: dirs, Log: log}, spec, args, o.JSON, stdout, stderr)
}

// callTool starts the engine in this process, runs one call and closes everything it started.
func callTool(ctx context.Context, s mcpSetup, spec *tools.ToolSpec, args []byte, jsonOut bool, stdout, stderr io.Writer) int {
	render := func(r *tools.Result, mask func(string) string) {
		mode := tools.ModeText
		if jsonOut {
			mode = tools.ModeJSON
		}
		out := tools.Render(r, mode)
		if mask != nil {
			out = mask(out)
		}
		fmt.Fprintln(stdout, out)
	}
	ro := runtime.Options{Config: s.Config, Dirs: s.Dirs, Version: version, Logger: s.Log}
	if s.Runtime != nil {
		s.Runtime(&ro)
	}
	svc, err := runtime.New(ctx, ro)
	if err != nil {
		if ctx.Err() != nil {
			render(tools.ErrorResult(action.Cancelled()), nil)
			return 130
		}
		s.Log.Error("the browser service could not start", "err", err)
		r := &tools.Result{Error: action.New(tools.CodeServiceUnavailable, "the browser service could not start",
			"Run `reya-browser paths` to check the directories, and see the error above.")}
		render(r, nil)
		return 3
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(cctx)
	}()
	tools.SetInternalErrorHook(func(ref string, cause error) {
		s.Log.Error("internal error", "ref", ref, "err", svc.Mask(cause.Error()))
	})
	defer tools.SetInternalErrorHook(nil)
	ag := agent.New(svc)
	reg, err := ag.Registry()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	caller := session.Caller{Owner: "cli:" + strconv.Itoa(os.Getpid()), PID: os.Getpid()}
	call := &tools.Call{Tool: spec.Name, Args: args, Owner: caller.Owner,
		Progress: func(_, _ float64, msg string) {
			if msg != "" {
				fmt.Fprintln(stderr, svc.Mask(msg))
			}
		}}
	r := reg.Invoke(agent.WithCaller(ctx, caller), call)
	out := ag.Render(r, tools.ModeText)
	if jsonOut {
		out = ag.Render(r, tools.ModeJSON)
		if !r.IsError() {
			// Added after the masking pass, like the HTTP API: base64 is not text to mask.
			out = tools.AppendImageJSON(out, r.Image)
		}
	} else if r.Image != nil && !r.IsError() && len(r.Artifacts) == 0 {
		out += fmt.Sprintf("\nimage %s, %d bytes: pass --save to write it to a file, or --json for base64", r.Image.MIME, len(r.Image.Data))
	}
	fmt.Fprintln(stdout, out)
	if errors.Is(ctx.Err(), context.Canceled) {
		return 130
	}
	return cli.ExitCode(r)
}
