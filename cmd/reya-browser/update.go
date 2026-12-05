package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
)

// Exit codes of `update`.
const (
	updateExitFailed    = 1
	updateExitUsage     = 2
	updateExitAvailable = 3 // --check: a newer release is available
)

const updateUsage = `Usage: reya-browser update [--check] [--version VERSION] [--yes] [--json]

Replace this reya-browser binary with the latest release from GitHub Releases, or with
--version VERSION (e.g. v0.2.0; an older version is installed only when named this way).

The release archive for this OS and architecture and its checksums.txt are downloaded over
HTTPS, and the archive is used only when its SHA-256 matches. Releases are not signed, so no
signature is checked. The new binary goes to a temporary file beside the old one and is renamed
over it, so the path always holds one whole binary; the previous one is kept as <binary>.old.
If the new binary does not start, the previous one is put back. A symlink to the binary is kept
and the file it points to is replaced. Nothing ever asks for sudo: when the binary's directory
is not writable, update says so and changes nothing.

Installed by Homebrew, npm, pip, pipx or go install, update prints the command that upgrades
it and changes nothing; in a container or a development build it explains why and changes
nothing.

Afterwards, a background service that runs with no session open is restarted on the new
binary (through launchd or systemd, or with start when start started it; one running in a
terminal is left alone), and update reports the version that came back. With sessions open it
is left running the old version, and update says how to restart it.

Flags:
  --check            only report: this version, the latest, the install method and what update
                     would do
  --version VERSION  install this release instead of the latest
  --yes              do not ask before replacing the binary (needed without a terminal)
  --json             print the result as JSON

Exit codes: 0 done (or nothing to do; with --check: up to date), 1 failed, 2 usage error,
3 (--check) a newer release is available.

The background service also checks once a day whether a newer release exists (update.check;
REYA_BROWSER_NO_UPDATE_CHECK=1 turns it off) and only shows it in status and doctor.
`

// updateEnv is what `update` needs from the system; tests fill it with a fake release server
// and temporary binaries.
type updateEnv struct {
	// setupErr is a problem found while setting up, reported when update runs.
	setupErr error
	version  string
	probe    selfupdate.Probe
	client   *selfupdate.Client
	// channel returns update.channel.
	channel func() (string, error)
	// confirm asks the user; nil means there is no terminal to ask on.
	confirm func(question string) bool
	// check runs the new binary to see it starts; nil means selfupdate.CheckStarts.
	check func(ctx context.Context, path string) (string, error)
	// afterUpdate deals with a running background service once the binary was replaced.
	afterUpdate func(newVersion, binary string, stdout, stderr io.Writer) serviceOutcome
}

// serviceOutcome is what happened to the background service after an update.
type serviceOutcome struct {
	// State is not-running, restarted, left-running (sessions open), or unknown.
	State   string `json:"state"`
	Version string `json:"version,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func defaultUpdateEnv() updateEnv {
	repo, err := selfupdate.RepoFrom(os.Getenv)
	env := updateEnv{
		setupErr: err,
		version:  version,
		probe:    selfupdate.DefaultProbe(version),
		client:   &selfupdate.Client{Repo: repo, Version: version},
		channel: func() (string, error) {
			l, err := config.LoadDefault()
			if err != nil {
				return "stable", err
			}
			return l.Config.Update.Channel, nil
		},
		afterUpdate: restartServiceAfterUpdate,
	}
	if isTerminal(os.Stdin) && isTerminal(os.Stderr) {
		env.confirm = func(q string) bool {
			fmt.Fprint(os.Stderr, q+" [y/N] ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			a := strings.ToLower(strings.TrimSpace(line))
			return a == "y" || a == "yes"
		}
	}
	return env
}

// updateReport is what `update --json` prints.
type updateReport struct {
	Current string `json:"current"`
	Latest  string `json:"latest,omitempty"`
	// Target is the version update installs (or would): the latest or --version.
	Target          string             `json:"target,omitempty"`
	UpdateAvailable bool               `json:"update_available"`
	Install         selfupdate.Install `json:"install"`
	// Action is what update does (or would do): none, update, downgrade, package-manager,
	// refuse-downgrade, or not-supported (container, development build).
	Action  string          `json:"action"`
	Message string          `json:"message"`
	Updated bool            `json:"updated"`
	Old     string          `json:"old,omitempty"`
	Service *serviceOutcome `json:"service,omitempty"`
	Error   string          `json:"error,omitempty"`
}

func runUpdate(args []string, env updateEnv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, updateUsage) }
	checkOnly := fs.Bool("check", false, "only report")
	want := fs.String("version", "", "install this release")
	yes := fs.Bool("yes", false, "do not ask")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return updateExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser update: unexpected argument %q\n", fs.Arg(0))
		return updateExitUsage
	}
	var explicit selfupdate.Version
	if *want != "" {
		v, ok := selfupdate.ParseVersion(*want)
		if !ok {
			fmt.Fprintf(stderr, "reya-browser update: --version %q is not a version such as v0.2.0\n", *want)
			return updateExitUsage
		}
		explicit = v
	}

	in := selfupdate.Detect(env.probe)
	rep := updateReport{Current: env.version, Install: in, Action: "none"}
	finish := func(code int) int {
		if *jsonOut {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Fprintln(stdout, string(b))
		} else if rep.Error != "" {
			fmt.Fprintln(stderr, "reya-browser update:", rep.Error)
		}
		return code
	}
	say := func(format string, a ...any) {
		if !*jsonOut {
			fmt.Fprintf(stdout, format+"\n", a...)
		}
	}
	fail := func(err error) int {
		rep.Error = err.Error()
		return finish(updateExitFailed)
	}

	if env.setupErr != nil {
		return fail(env.setupErr)
	}
	cur, curOK := selfupdate.ParseVersion(env.version)
	switch {
	case in.Method == selfupdate.MethodDev:
		rep.Action, rep.Message = "not-supported", in.Reason
	case in.Managed() && (!*checkOnly || !curOK):
		rep.Action, rep.Message = managedAction(in)
	case !curOK:
		rep.Action = "not-supported"
		rep.Message = fmt.Sprintf("this build's version %q is not a release version, so it cannot be compared with releases", env.version)
	}
	if rep.Action != "none" {
		say("%s", rep.Message)
		return finish(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	target := explicit
	if *want == "" || *checkOnly {
		channel, err := env.channel()
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser update: warning: the configuration cannot be used (%v); using the stable channel\n", err)
		}
		latest, err := env.client.Latest(ctx, channel)
		if err != nil {
			return fail(err)
		}
		rep.Latest = latest.String()
		if *want == "" {
			target = latest
		}
	}
	rep.Target = target.String()
	order := target.Compare(cur)
	rep.UpdateAvailable = order > 0

	switch {
	case in.Managed():
		rep.Action, rep.Message = managedAction(in)
	case order == 0:
		rep.Action, rep.Message = "none", fmt.Sprintf("reya-browser %s is up to date", cur)
	case order < 0 && *want == "":
		rep.Action = "refuse-downgrade"
		rep.Message = fmt.Sprintf("this version %s is newer than the latest release %s; nothing to do (pass --version %s to install that anyway)", cur, target, target.Tag())
	case order < 0:
		rep.Action = "downgrade"
		rep.Message = fmt.Sprintf("would replace %s %s with the older %s", in.Path, cur, target)
	default:
		rep.Action = "update"
		rep.Message = fmt.Sprintf("would replace %s %s with %s", in.Path, cur, target)
	}

	if *checkOnly {
		if !*jsonOut {
			fmt.Fprintf(stdout, "current   %s\n", cur)
			if rep.Latest != "" {
				fmt.Fprintf(stdout, "latest    %s\n", rep.Latest)
			}
			fmt.Fprintf(stdout, "install   %s (%s)\n", in.Method, in.Path)
			fmt.Fprintln(stdout, rep.Message)
		}
		if rep.UpdateAvailable {
			return finish(updateExitAvailable)
		}
		return finish(0)
	}
	if rep.Action != "update" && rep.Action != "downgrade" {
		say("%s", rep.Message)
		return finish(0)
	}

	binary, err := selfupdate.ResolveTarget(in.Path)
	if err != nil {
		return fail(fmt.Errorf("cannot tell which file to replace: %w", err))
	}
	if err := selfupdate.CheckWritable(binary); err != nil {
		return fail(err)
	}
	if err := selfupdate.CheckBinaryLocation(binary); err != nil {
		return fail(err)
	}
	verb := "Update"
	if rep.Action == "downgrade" {
		verb = "Downgrade"
	}
	if !*yes {
		q := fmt.Sprintf("%s %s from %s to %s?", verb, binary, cur, target)
		if env.confirm == nil {
			return fail(errors.New("not asking without a terminal: pass --yes to replace the binary"))
		}
		if !env.confirm(q) {
			rep.Action, rep.Message = "none", "nothing was changed"
			say("%s", rep.Message)
			return finish(0)
		}
	}
	unlock, err := selfupdate.Lock(binary)
	if err != nil {
		return fail(err)
	}
	defer unlock()

	tmp, err := os.MkdirTemp("", "reya-browser-update-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)
	say("downloading reya-browser %s…", target)
	archive, err := env.client.Download(ctx, target, tmp)
	if err != nil {
		return fail(err)
	}
	say("checksum verified (SHA-256, checksums.txt)")
	res, err := selfupdate.Replace(ctx, archive, binary, selfupdate.Options{MaxBinary: env.client.MaxArchive, Check: env.check, Want: &target})
	if err != nil {
		return fail(err)
	}
	rep.Updated, rep.Old = true, res.Old
	rep.Message = fmt.Sprintf("replaced %s: %s → %s (the previous binary is kept as %s)", binary, cur, target, res.Old)
	say("%s", rep.Message)
	if env.afterUpdate != nil {
		var out io.Writer = stdout
		if *jsonOut {
			out = io.Discard
		}
		o := env.afterUpdate(target.String(), binary, out, stderr)
		rep.Service = &o
	}
	return finish(0)
}

// managedAction is what update does for a binary it does not own.
func managedAction(in selfupdate.Install) (action, message string) {
	switch {
	case in.Method == selfupdate.MethodContainer || in.Method == selfupdate.MethodDev:
		return "not-supported", in.Reason
	case in.Command == "":
		return "package-manager", in.Reason
	}
	return "package-manager", fmt.Sprintf("reya-browser was installed with %s (%s); upgrade it with:\n  %s", in.Method, in.Path, in.Command)
}

// restartServiceAfterUpdate restarts the background service of this data directory on the new
// binary when it runs with no session open. With sessions open, or when it cannot tell, it
// leaves the service alone and says how to restart it.
func restartServiceAfterUpdate(newVersion, binary string, stdout, stderr io.Writer) serviceOutcome {
	loaded, err := config.LoadDefault()
	if err != nil {
		return serviceOutcome{State: "unknown", Detail: err.Error()}
	}
	dirs, err := config.ResolveDirs()
	if err != nil {
		return serviceOutcome{State: "unknown", Detail: err.Error()}
	}
	c := newController(loaded.Config, dirs)
	if !c.running() {
		return serviceOutcome{State: "not-running"}
	}
	how := "restart it when its sessions are done: `reya-browser stop`, then `reya-browser start` (or, for a service installed with `service install`, `reya-browser stop` and `reya-browser service install`)"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	h, err := c.health(ctx)
	cancel()
	if err != nil {
		fmt.Fprintf(stdout, "the background service is running but did not answer (%v), so it was not restarted; it may still run the old version: %s\n", err, how)
		return serviceOutcome{State: "unknown", Detail: err.Error()}
	}
	if o, restart := restartDecision(h, newVersion); !restart {
		if o.State == "left-running" {
			fmt.Fprintf(stdout, "the background service still runs version %s with %s open, so it was not restarted; %s\n", h.Version, o.Detail, how)
		}
		return o
	}
	return restartService(c, dirs, newVersion, binary, h, stdout, stderr)
}

// restartDecision says whether a service that answered h may be restarted on newVersion: only
// when it runs another version and has no session open. An unknown session count counts as
// sessions open.
func restartDecision(h health, newVersion string) (serviceOutcome, bool) {
	o := serviceOutcome{State: "left-running", Version: h.Version}
	switch {
	case h.Version == newVersion:
		o.State = "current"
		return o, false
	case h.Sessions == nil:
		o.Detail = "an unknown number of sessions"
		return o, false
	case *h.Sessions > 0:
		o.Detail = fmt.Sprintf("%d session(s)", *h.Sessions)
		return o, false
	}
	return o, true
}

// restartService restarts the idle service on the new binary: through the service manager
// when it runs the service, with the new binary's `start` when `start` started it (the daemon
// leads a session of its own). A daemon started any other way, such as in a terminal, is left
// alone: stopping it would end it there and bring it back somewhere else. The stop asks the
// daemon to stop only while it is idle, so a session opened meanwhile keeps it running.
func restartService(c *controller, dirs config.Dirs, newVersion, binary string, h health, stdout, stderr io.Writer) serviceOutcome {
	o := serviceOutcome{State: "left-running", Version: h.Version}
	manual := fmt.Sprintf("restart it yourself to run %s (`reya-browser stop`, then start it again the way you started it)", newVersion)
	senv := defaultServiceEnv()
	senv.Dirs = func() (config.Dirs, error) { return dirs, nil }
	m, spec := serviceManager(senv, dirs)
	if senv.GOOS == "windows" && taskEnv(senv, &spec) != nil {
		spec.Env = nil
	}
	managed, jobExe := false, ""
	if senv.GOOS == "darwin" || senv.GOOS == "linux" || senv.GOOS == "windows" {
		if st, err := m.Status(spec); err == nil && st.Installed && st.Running {
			managed, jobExe = true, st.Exe
		}
	}
	if !managed {
		pid, err := c.verifiedDaemon()
		leader := false
		if err == nil {
			leader, err = sessionLeader(pid)
		}
		if err != nil || !leader {
			o.Detail = "not started by `reya-browser start` or a service manager"
			fmt.Fprintf(stdout, "the background service still runs version %s; it was not started by `reya-browser start` or a service manager (it may be running in a terminal), so update left it alone: %s\n", h.Version, manual)
			return o
		}
	}
	refused, err := c.askToStopIfIdle()
	switch {
	case refused:
		o.Detail = "a session was opened"
		fmt.Fprintf(stdout, "the background service still runs version %s: a session was opened, so it was not restarted; %s\n", h.Version, manual)
		return o
	case err != nil:
		o.Detail = err.Error()
		fmt.Fprintf(stdout, "the background service still runs version %s: it did not take the stop request (%v); %s\n", h.Version, err, manual)
		return o
	}
	if !c.waitStopped(2*stopGrace + 10*time.Second) {
		o.Detail = "it did not stop"
		fmt.Fprintf(stdout, "the background service (version %s) did not stop in time; %s\n", h.Version, manual)
		return o
	}
	if managed {
		err = m.Start()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, cerr := exec.CommandContext(ctx, binary, "start").CombinedOutput()
		cancel()
		if cerr != nil {
			err = fmt.Errorf("%v: %s", cerr, strings.TrimSpace(string(out)))
		}
	}
	if err != nil {
		o.State, o.Detail = "stopped", err.Error()
		fmt.Fprintf(stderr, "reya-browser update: the background service was stopped but did not start again: %v; start it with `reya-browser start`\n", err)
		return o
	}
	// Ask who came back: a job may run another binary than the one just replaced.
	running := ""
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		h2, err := c.health(ctx)
		cancel()
		if err == nil {
			running = h2.Version
			break
		}
	}
	switch {
	case running == "":
		o.State, o.Version, o.Detail = "unknown", "", "it was started again but does not answer yet"
		fmt.Fprintln(stdout, "the background service was restarted but does not answer yet: see `reya-browser status`")
	case running != newVersion:
		o.State, o.Version = "restarted-other-version", running
		o.Detail = fmt.Sprintf("it runs version %s, not %s", running, newVersion)
		where := ""
		if jobExe != "" && jobExe != binary {
			where = fmt.Sprintf(" (its job runs %s)", jobExe)
		}
		fmt.Fprintf(stdout, "the background service was restarted but runs version %s, not %s%s: it is started from another installation; run `reya-browser service install` from the one you use\n", running, newVersion, where)
	default:
		o.State, o.Version = "restarted", running
		fmt.Fprintf(stdout, "restarted the background service (no session was open); it now runs version %s\n", running)
	}
	return o
}

// askToStopIfIdle asks the daemon to stop only if no session exists or is being created;
// refused reports that it declined because one does.
func (c *controller) askToStopIfIdle() (refused bool, err error) {
	tok, err := tokenFor(c.cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.request(ctx, http.MethodPost, "/v1/admin/shutdown?if_idle=1", tok)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return false, nil
	case http.StatusConflict:
		return true, nil
	}
	return false, fmt.Errorf("the daemon answered %s (%s)", res.Status, res.Header.Get("X-Reya-Error"))
}

// updateStatusLine is the daily check's news for `status` and `doctor`, or "".
func updateStatusLine(cfg config.Config, dirs config.Dirs) string {
	if !cfg.Update.Check {
		return ""
	}
	return selfupdate.Notice(dirs.Data, version, cfg.Update.Channel)
}

// doctorUpdate reports the daily update check.
func doctorUpdate(cfg config.Config, dirs config.Dirs) doctorCheck {
	c := doctorCheck{Name: "update", Status: checkOK, Details: map[string]any{"check": cfg.Update.Check, "version": version}}
	if _, ok := selfupdate.ParseVersion(version); !ok {
		c.Status, c.Summary = checkSkip, "development build: not compared with releases"
		return c
	}
	if !cfg.Update.Check {
		c.Status, c.Summary = checkSkip, "the daily update check is off (update.check); `reya-browser update --check` asks now"
		return c
	}
	st, ok := selfupdate.ReadCheck(dirs.Data)
	if !ok || st.CheckedAt.IsZero() {
		c.Summary = "not checked yet: the background service checks once a day (`reya-browser update --check` asks now)"
		return c
	}
	c.Details["checked_at"], c.Details["latest"] = st.CheckedAt, st.Latest
	if v, newer := st.Newer(version, cfg.Update.Channel); newer {
		c.Status, c.Summary = checkWarn, "a newer version "+v.String()+" is available: run reya-browser update"
		c.Details["available"] = v.String()
		return c
	}
	c.Summary = "up to date as of the last daily check (" + st.CheckedAt.Local().Format("2006-01-02 15:04") + ")"
	return c
}

// startUpdateCheck runs the daily notify-only check in the background service until ctx ends,
// when update.check is on, the build is a release and the process is not a test. It never
// downloads or replaces anything, and its failures are not reported.
func startUpdateCheck(ctx context.Context, cfg config.Config, dirs config.Dirs, log *slog.Logger) {
	if !selfupdate.CheckEnabled(cfg.Update.Check, version) {
		return
	}
	repo, err := selfupdate.RepoFrom(os.Getenv)
	if err != nil {
		log.Debug("the daily update check is off", "err", err)
		return
	}
	ch := &selfupdate.Checker{Client: &selfupdate.Client{Repo: repo, Version: version}, Channel: cfg.Update.Channel, DataDir: dirs.Data}
	go ch.Run(ctx)
}
