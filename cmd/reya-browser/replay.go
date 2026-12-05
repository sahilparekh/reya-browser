package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const replayUsage = `Usage: reya-browser replay list [--json]
       reya-browser replay show NAME
       reya-browser replay save SESSION NAME [--param NAME=VALUE]… [--from ID] [--to ID] [--last N]
                                [--description TEXT] [--force]
       reya-browser replay import FILE [--name NAME] [--force]
       reya-browser replay delete NAME
       reya-browser replay run NAME [--param NAME=VALUE]… [--json] [--headless | --headed]

Replay scripts: a task an agent did, kept as steps that run again without a model.

list    the scripts in the library (<data>/replays), with their parameters and the secrets
        they name (never values)
show    print a script
save    make a script from a session's action log (by id or name; the session may have ended).
        --param NAME=VALUE turns a value typed in the session into a parameter; a value that is
        a secret placeholder (<secret>NAME</secret>) makes a secret parameter. --from/--to take
        action ids from ` + "`trace log`" + `; --last keeps the last N commands
import  check a script file (one an agent saved in its export folder, or one edited by hand)
        and add it to the library
delete  remove a script from the library
run     run a script in a new session of this process. A secret parameter takes a reference:
        --param pass='<secret>NAME</secret>'

Names are lowercase, with at most one '/', such as app.test/invoice. Nothing is overwritten
without --force. Save and import use the background service when it runs.

Exit codes: 0 done, 2 usage error; otherwise the command failed (a run names the step that
stopped it and why).
`

// paramFlags collects repeated --param NAME=VALUE flags.
type paramFlags map[string]string

func (p paramFlags) String() string { return "" }

func (p paramFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return errors.New("want NAME=VALUE")
	}
	if _, dup := p[k]; dup {
		return fmt.Errorf("%s is given twice", k)
	}
	p[k] = val
	return nil
}

func runReplay(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(stdout, replayUsage)
		return 0
	}
	verb := args[0]
	fs := flag.NewFlagSet("replay "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, replayUsage) }
	params := paramFlags{}
	var (
		jsonOut, force         bool
		from, to, desc, rename string
		last                   int
		headless, headed       bool
		want                   int
	)
	switch verb {
	case "list":
		fs.BoolVar(&jsonOut, "json", false, "print JSON")
	case "show", "delete":
		want = 1
	case "save":
		want = 2
		fs.Var(params, "param", "NAME=VALUE: a typed value that becomes a parameter (repeatable)")
		fs.StringVar(&from, "from", "", "first action id")
		fs.StringVar(&to, "to", "", "last action id")
		fs.IntVar(&last, "last", 0, "keep the last N commands")
		fs.StringVar(&desc, "description", "", "what the script does")
		fs.BoolVar(&force, "force", false, "replace a script of the same name")
	case "import":
		want = 1
		fs.StringVar(&rename, "name", "", "the script's name (default: the name in the file)")
		fs.BoolVar(&force, "force", false, "replace a script of the same name")
	case "run":
		want = 1
		fs.Var(params, "param", "NAME=VALUE (repeatable)")
		fs.BoolVar(&jsonOut, "json", false, "print the JSON envelope")
		fs.BoolVar(&headless, "headless", false, "run the browser headless")
		fs.BoolVar(&headed, "headed", false, "show the browser window")
	default:
		fmt.Fprintf(stderr, "reya-browser replay: unknown command %q\n", verb)
		fmt.Fprint(stderr, replayUsage)
		return 2
	}
	pos, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return usageCode(err)
	}
	if len(pos) != want || last < 0 || (headless && headed) {
		fmt.Fprint(stderr, replayUsage)
		return 2
	}
	cmd := "replay " + verb
	switch verb {
	case "run":
		return replayRun(pos[0], params, jsonOut, headless, headed, stdout, stderr)
	}
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return 1
	}
	lib := replay.Library{Root: runtime.ReplaysDir(dirs)}
	switch verb {
	case "list":
		return replayList(lib, jsonOut, stdout, stderr)
	case "show":
		return replayShow(lib, loaded.Config, pos[0], stdout, stderr)
	case "delete":
		if err := lib.Delete(pos[0]); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
		fmt.Fprintf(stdout, "deleted %s\n", pos[0])
		return 0
	case "save":
		body, _ := json.Marshal(map[string]any{"name": pos[1], "description": desc, "from": from, "to": to,
			"last": last, "params": map[string]string(params), "force": force})
		return replayService(cmd, loaded.Config, dirs, http.MethodPost, "/v1/sessions/"+url.PathEscape(pos[0])+"/replay", body,
			func(svc *runtime.Service) (any, error) {
				st := svc.Recordings()
				if st == nil {
					return nil, errors.New("the action log is off")
				}
				m, ok := st.Find(pos[0])
				if !ok {
					return nil, fmt.Errorf("there is no recording of session %q", pos[0])
				}
				saved, path, b, err := svc.SaveReplay(m.Session, replay.SaveOptions{Name: pos[1], Description: desc,
					From: from, To: to, Last: last, Params: params}, svc.Replays(), force)
				if err != nil {
					return nil, err
				}
				names := make([]string, 0, len(saved.Script.Params))
				for _, p := range saved.Script.Params {
					names = append(names, p.Name)
				}
				d := map[string]any{"name": saved.Script.Name, "path": path, "bytes": len(b), "steps": len(saved.Script.Steps),
					"params": names, "secrets": saved.Script.SecretNames(), "kept": saved.Kept, "dropped": saved.Dropped}
				if len(saved.Warnings) > 0 {
					d["warnings"] = saved.Warnings
				}
				return d, nil
			}, stdout, stderr)
	}
	// import
	b, err := readScriptFile(pos[0])
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	name := rename
	if name == "" {
		var head struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(b, &head)
		name = head.Name
	}
	if err := replay.CheckName(name); err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	if rename != "" {
		// The file names itself; a new name is written into it.
		sc, err := replay.Parse(b, loaded.Config.Record.ReplayMaxSteps)
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
		sc.Name = rename
		if b, err = sc.Encode(); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
	}
	q := ""
	if force {
		q = "?force=true"
	}
	return replayService(cmd, loaded.Config, dirs, http.MethodPut, "/v1/replays/"+escapeName(name)+q, b,
		func(svc *runtime.Service) (any, error) {
			sc, path, err := svc.ImportReplay(name, b, force)
			if err != nil {
				return nil, err
			}
			return map[string]any{"name": sc.Name, "path": path, "steps": len(sc.Steps), "secrets": sc.SecretNames()}, nil
		}, stdout, stderr)
}

// escapeName escapes each part of a script name for a URL path.
func escapeName(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// readScriptFile reads a script file: a regular file, at most the script size limit.
func readScriptFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, replay.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > replay.MaxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, replay.MaxBytes)
	}
	return b, nil
}

// replayService sends an operator request to the background service when it runs; otherwise
// it starts the engine in this process (no browser) and calls local. Either way the masker and
// the vault of this data folder check what is written.
func replayService(cmd string, cfg config.Config, dirs config.Dirs, method, path string, body []byte,
	local func(*runtime.Service) (any, error), stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var data any
	if newController(cfg, dirs).running() {
		r, code := operatorCall(ctx, cmd, method, path, body, stderr)
		if code != 0 {
			return 1
		}
		data = r.Data
	} else {
		log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
		svc, err := runtime.New(ctx, runtime.Options{Config: cfg, Dirs: dirs, Version: version, Logger: log})
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: the engine could not start: %v\n", cmd, err)
			return 1
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			svc.Close(cctx)
		}()
		d, err := local(svc)
		if err != nil {
			r := tools.ErrorResult(err)
			fmt.Fprintf(stderr, "reya-browser %s: %s\n", cmd, svc.Mask(tools.Render(r, tools.ModeText)))
			return 1
		}
		b, _ := json.Marshal(d)
		data = json.RawMessage(svc.MaskBytes(b))
	}
	var d struct {
		Name     string   `json:"name"`
		Path     string   `json:"path"`
		Steps    int      `json:"steps"`
		Params   []string `json:"params"`
		Secrets  []string `json:"secrets"`
		Kept     int      `json:"kept"`
		Dropped  int      `json:"dropped"`
		Warnings []string `json:"warnings"`
	}
	b, _ := json.Marshal(data)
	_ = json.Unmarshal(b, &d)
	fmt.Fprintf(stdout, "%s: %d steps", d.Name, d.Steps)
	if d.Kept+d.Dropped > 0 {
		fmt.Fprintf(stdout, " from %d commands (%d left out)", d.Kept, d.Dropped)
	}
	if len(d.Params) > 0 {
		fmt.Fprintf(stdout, "; params %s", strings.Join(d.Params, ", "))
	}
	if len(d.Secrets) > 0 {
		fmt.Fprintf(stdout, "; secrets %s", strings.Join(d.Secrets, ", "))
	}
	fmt.Fprintf(stdout, "\nfile: %s\n", d.Path)
	for _, w := range d.Warnings {
		fmt.Fprintln(stdout, "note:", w)
	}
	return 0
}

func replayList(lib replay.Library, jsonOut bool, stdout, stderr io.Writer) int {
	list, err := lib.List()
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser replay list: %v\n", err)
		return 1
	}
	if jsonOut {
		if list == nil {
			list = []replay.Info{}
		}
		b, _ := json.MarshalIndent(map[string]any{"replays": list}, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no replay scripts")
		return 0
	}
	for _, in := range list {
		if in.Problem != "" {
			fmt.Fprintf(stdout, "%-32s cannot be used: %s\n", in.Name, in.Problem)
			continue
		}
		line := fmt.Sprintf("%-32s %3d steps  %s", in.Name, in.Steps, in.Modified.Local().Format("2006-01-02 15:04"))
		if len(in.Params) > 0 {
			line += "  params " + strings.Join(in.Params, ",")
		}
		if len(in.Secrets) > 0 {
			line += "  secrets " + strings.Join(in.Secrets, ",")
		}
		if in.Description != "" {
			line += "  · " + in.Description
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

func replayShow(lib replay.Library, cfg config.Config, name string, stdout, stderr io.Writer) int {
	b, _, err := lib.Read(name)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser replay show: %v\n", err)
		return 1
	}
	if _, err := replay.Parse(b, cfg.Record.ReplayMaxSteps); err != nil {
		fmt.Fprintf(stderr, "reya-browser replay show: the script cannot be run as it is: %v\n", err)
		return 1
	}
	_, _ = stdout.Write(b)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	return 0
}

// replayRun runs a script in a session of this process, through the same tool call an agent
// makes (record action=run), so every guard applies.
func replayRun(name string, params paramFlags, jsonOut, headless, headed bool, stdout, stderr io.Writer) int {
	spec, ok := tools.Lookup("record")
	if !ok {
		fmt.Fprintln(stderr, "reya-browser replay run: no record tool")
		return 1
	}
	args, _ := json.Marshal(map[string]any{"action": "run", "name": name, "params": map[string]string(params)})
	var flags []config.Flag
	if headless || headed {
		flags = append(flags, config.Flag{Key: "browser.headless", Value: strconv.FormatBool(headless),
			Name: map[bool]string{true: "--headless", false: "--headed"}[headless]})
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
		return 1
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return callTool(ctx, mcpSetup{Config: loaded.Config, Dirs: dirs, Log: log}, spec, args, jsonOut, stdout, stderr)
}
