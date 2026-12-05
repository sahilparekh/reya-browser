package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
	"github.com/sahilparekh/reya-browser/internal/service"
)

// serviceEnv is what `service` needs from the system; tests fill it with a fake runner and
// temporary directories.
type serviceEnv struct {
	GOOS   string
	EUID   int
	User   string
	Home   string
	Exe    string
	Getenv func(string) string
	Run    service.Runner
	// Dirs resolves the directories the service will use.
	Dirs func() (config.Dirs, error)
	// Running reports whether a daemon runs for these directories.
	Running   func(config.Dirs) bool
	Environ   func() []string
	LingerDir string
	// UserID is, on Windows, who the Scheduled Task runs as (the user's SID).
	UserID string
	// Persistent looks a variable up in the user's and the machine's stored environment
	// (Windows), which a Scheduled Task starts with.
	Persistent func(name string) (string, bool)
	// CheckBinary refuses a binary another account could replace (nil: no check, in tests).
	CheckBinary func(exe string) error
}

func defaultServiceEnv() serviceEnv {
	exe, _ := os.Executable()
	exe = invokedPath(os.Args[0], exe)
	home, _ := os.UserHomeDir()
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("LOGNAME")
	}
	if user == "" && runtime.GOOS == "windows" {
		user = os.Getenv("USERNAME")
	}
	return serviceEnv{GOOS: runtime.GOOS, EUID: os.Geteuid(), User: user, Home: home, Exe: exe,
		UserID: currentUserID(), Persistent: persistentEnv, CheckBinary: selfupdate.CheckBinaryLocation,
		Getenv: os.Getenv, Environ: os.Environ, Run: service.ExecRunner{}, Dirs: config.ResolveDirs,
		Running: func(d config.Dirs) bool {
			_, held := lockHolder(filepath.Join(d.Run, "daemon.lock"))
			return held
		}}
}

// invokedPath prefers the path the user ran, such as a package manager's stable symlink, over
// exe (os.Executable resolves symlinks on Linux, which would pin the job to a versioned path that
// an upgrade removes), when it is absolute or found on PATH and is the same file.
func invokedPath(arg0, exe string) string {
	p := arg0
	if !strings.ContainsRune(p, filepath.Separator) {
		lp, err := exec.LookPath(p)
		if err != nil {
			return exe
		}
		p = lp
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return exe
	}
	a, err1 := os.Stat(p)
	b, err2 := os.Stat(exe)
	if err1 != nil || err2 != nil || !os.SameFile(a, b) {
		return exe
	}
	return p
}

// binaryWarning says why a binary path may not last, or "".
func binaryWarning(exe, tmp string) string {
	if strings.Contains(exe, string(filepath.Separator)+"go-build") ||
		(tmp != "" && strings.HasPrefix(exe, filepath.Clean(tmp)+string(filepath.Separator))) {
		return "it is in a temporary directory (a `go run` build?) and may vanish; install reya-browser and run `service install` from there"
	}
	for _, seg := range strings.Split(filepath.Dir(exe), string(filepath.Separator)) {
		for i := 1; i+1 < len(seg); i++ {
			if seg[i] == '.' && seg[i-1] >= '0' && seg[i-1] <= '9' && seg[i+1] >= '0' && seg[i+1] <= '9' {
				return "its directory looks versioned (" + seg + "); if an upgrade moves it, run `service install` again from the stable path (a package manager's bin link)"
			}
		}
	}
	return ""
}

const serviceUsage = `Usage: reya-browser service install [--allow-root] | uninstall | status [--json]

Run the background service under your own service manager, so it starts at login and restarts
if it fails: a LaunchAgent (~/Library/LaunchAgents/` + service.Label + `.plist) on macOS, a
systemd user unit (~/.config/systemd/user/` + service.UnitName + `) on Linux, a Scheduled Task
that runs at your logon (ReyaBrowser-<hash of your SID>, in your own session) on Windows. It runs
` + "`reya-browser daemon`" + ` from this binary's path, logging to the log directory
(` + "`reya-browser paths`" + `). The job file holds no token or secret.

install is safe to repeat: a changed job is reloaded, a stopped one started. uninstall stops the
service (closing its sessions) and removes the file. ` + "`reya-browser stop`" + ` stops the service
until the next login without removing it.

Exit codes: 0 done (status: running), 1 failed (status: installed, not running), 2 usage error,
3 (status) not installed.
`

func runService(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, serviceUsage)
		if len(args) == 0 {
			return ctlExitUsage
		}
		return 0
	}
	fs := flag.NewFlagSet("service "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, serviceUsage) }
	allowRoot := fs.Bool("allow-root", false, "install for root (the browser then runs without its sandbox)")
	jsonOut := fs.Bool("json", false, "status as JSON")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return ctlExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reya-browser service: unexpected argument %q\n", fs.Arg(0))
		return ctlExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "reya-browser service %s: %v\n", args[0], err)
		return ctlExitFailed
	}
	if env.GOOS != "darwin" && env.GOOS != "linux" && env.GOOS != "windows" {
		return fail(fmt.Errorf("not supported on %s", env.GOOS))
	}
	dirs, err := env.Dirs()
	if err != nil {
		return fail(err)
	}
	if env.User == "" || env.Home == "" {
		return fail(errors.New("cannot tell the user name or home directory (USER, HOME)"))
	}
	m, spec := serviceManager(env, dirs)
	if env.GOOS == "windows" {
		if err := taskEnv(env, &spec); err != nil {
			if args[0] == "install" {
				return fail(err)
			}
			spec.Env = nil // status compares with the task install would write once it is stored
		}
	}

	switch args[0] {
	case "install":
		switch {
		case env.EUID == 0 && !*allowRoot:
			return fail(errors.New("refusing to install for root: the browser's sandbox needs a normal user, " +
				"so run it as one (pass --allow-root to install anyway, without the sandbox)"))
		case !filepath.IsAbs(env.Exe):
			return fail(fmt.Errorf("cannot tell where this binary is (%q)", env.Exe))
		}
		if env.CheckBinary != nil {
			if err := env.CheckBinary(env.Exe); err != nil {
				return fail(err)
			}
		}
		if w := binaryWarning(env.Exe, os.TempDir()); w != "" {
			fmt.Fprintf(stderr, "reya-browser service install: warning: the job will run %s, but %s\n", env.Exe, w)
		}
		st, err := m.Status(spec)
		if err != nil {
			return fail(err)
		}
		if !st.Running && env.Running(dirs) {
			return fail(errors.New("a service started with `reya-browser start` is running; " +
				"stop it with `reya-browser stop`, then run `reya-browser service install` again"))
		}
		if err := dirs.Ensure(); err != nil {
			return fail(err)
		}
		if err := m.Install(spec, stdout); err != nil {
			return fail(err)
		}
		for _, kv := range env.Environ() {
			if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "REYA_BROWSER_") && name != config.HomeEnv {
				fmt.Fprintln(stdout, "note: REYA_BROWSER_* settings of this shell are not passed to the service; put them in", dirs.ConfigFile())
				break
			}
		}
		fmt.Fprintln(stdout, "logs:", dirs.Logs)
		return 0
	case "uninstall":
		if err := m.Uninstall(stdout); err != nil {
			return fail(err)
		}
		return 0
	case "status":
		st, err := m.Status(spec)
		if *jsonOut {
			b, _ := json.Marshal(st)
			fmt.Fprintln(stdout, string(b))
		} else {
			printServiceState(stdout, env.GOOS, st, env.User)
		}
		switch {
		case err != nil:
			return fail(err)
		case !st.Installed:
			return ctlExitNotRunning
		case !st.Running:
			return ctlExitFailed
		}
		return 0
	}
	fmt.Fprintf(stderr, "reya-browser service: unknown command %q\n", args[0])
	return ctlExitUsage
}

// serviceManager is the service manager of this user and the job it would install.
func serviceManager(env serviceEnv, dirs config.Dirs) (service.Manager, service.Spec) {
	m := service.Manager{GOOS: env.GOOS, UID: env.EUID, User: env.User, Run: env.Run, LingerDir: env.LingerDir,
		Dir: filepath.Join(env.Home, "Library", "LaunchAgents")}
	if env.GOOS == "linux" {
		cfg := env.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(cfg) {
			cfg = filepath.Join(env.Home, ".config")
		}
		m.Dir = filepath.Join(cfg, "systemd", "user")
	}
	if env.GOOS == "windows" {
		m.Dir, m.UserID = dirs.Data, env.UserID
	}
	return m, service.Spec{Exe: env.Exe, Logs: dirs.Logs, Env: service.SpecEnv(env.Getenv)}
}

// taskEnv checks, on Windows, that the directory variables of this shell are what the
// Scheduled Task will start with: a task cannot carry variables, it gets the user's stored
// environment. Those that match are left out of the job; one that does not refuses the install
// with how to store it. XDG variables do not move directories on Windows and are left out.
func taskEnv(env serviceEnv, spec *service.Spec) error {
	var keep, differ []string
	for _, kv := range spec.Env {
		name, val, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "XDG_") {
			continue
		}
		if env.Persistent != nil {
			if stored, ok := env.Persistent(name); ok && filepath.Clean(stored) == val {
				continue
			}
		}
		keep = append(keep, kv)
		differ = append(differ, name)
	}
	spec.Env = keep
	if len(differ) > 0 {
		return fmt.Errorf("%s is set in this shell but not stored for your account, and the Scheduled Task starts "+
			"with your stored environment; store it (setx %s \"<value>\"), open a new terminal and install again", strings.Join(differ, ", "), differ[0])
	}
	return nil
}

func printServiceState(w io.Writer, goos string, st service.State, user string) {
	if !st.Installed {
		fmt.Fprintln(w, "not installed ("+st.Path+")")
		if st.Loaded {
			fmt.Fprintln(w, "  but the manager still has the job: run `reya-browser service uninstall`")
		}
		return
	}
	fmt.Fprintln(w, "installed       "+st.Path)
	if st.Exe != "" {
		fmt.Fprintln(w, "binary          "+st.Exe)
	}
	if st.ExeMissing {
		fmt.Fprintln(w, "  that binary no longer exists, so the job cannot start: run `reya-browser service install` from the one you use now")
	}
	if !st.Current {
		fmt.Fprintln(w, "  differs from what this binary would write: run `reya-browser service install` to update it")
	}
	loaded := map[string]string{"darwin": "loaded", "linux": "enabled", "windows": "registered"}[goos]
	fmt.Fprintf(w, "%-15s %t\nrunning         %t\n", loaded, st.Loaded, st.Running)
	if st.Detail != "" {
		fmt.Fprintln(w, "manager         "+st.Detail)
	}
	if goos == "linux" && !st.Linger {
		fmt.Fprintf(w, "linger          off: it runs only while %s is logged in (loginctl enable-linger %s)\n", user, user)
	}
}
