package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cft"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/stealth/detect"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Check statuses.
const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "fail"
	checkSkip = "skip"
)

// doctorCheck is one line of the report.
type doctorCheck struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Details map[string]any `json:"details,omitempty"`
}

// doctorReport is what doctor prints with --json.
type doctorReport struct {
	OK      bool          `json:"ok"`
	Version string        `json:"version"`
	OS      string        `json:"os"`
	Checks  []doctorCheck `json:"checks"`
}

// doctorEnv is what doctor reads; tests replace the configuration and the daemon probe.
type doctorEnv struct {
	load    func() (*config.Loaded, error)
	dirs    func() (config.Dirs, error)
	running func(config.Config, config.Dirs) (bool, *health)
	cft     func(*cft.Options)
	// discover replaces browser discovery (tests).
	discover func(ctx context.Context, b config.Browser, cache string) (browser.Binary, []string, error)
	// display replaces the display probe (tests).
	display func(config.Config) displayProbe
	// stealthRun replaces the detection run of doctor --stealth (tests).
	stealthRun func(context.Context, detect.Options) (*detect.Report, error)
}

func defaultDoctorEnv() doctorEnv {
	return doctorEnv{
		load: func() (*config.Loaded, error) { return config.LoadDefault() },
		dirs: config.ResolveDirs,
		running: func(cfg config.Config, d config.Dirs) (bool, *health) {
			c := newController(cfg, d)
			if !c.running() {
				return false, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			h, err := c.health(ctx)
			if err != nil {
				return true, nil
			}
			return true, &h
		},
	}
}

// runDoctor checks the installation: browser, Chrome for Testing cache, configuration, vault,
// profile folders, background service and country database. It changes nothing and downloads
// nothing.
func runDoctor(args []string, env doctorEnv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print the report as JSON")
	stealthOut := fs.Bool("stealth", false, "run the built-in detection suite against the browser sessions would get (takes about half a minute)")
	headed := fs.Bool("headed", false, "with --stealth: run the browser with a window instead of headless")
	timeout := fs.Duration("timeout", defaultStealthTimeout, "with --stealth: the longest the whole run may take")
	recordDOM := fs.Bool("record-dom", false, "with --stealth: record every page's DOM as record.visual = \"dom\" does, and check that pages cannot tell")
	fs.Usage = func() {
		fmt.Fprint(stderr, "usage: reya-browser doctor [--json]\n       reya-browser doctor --stealth [--headed] [--record-dom] [--timeout 5m] [--json]\n\n"+
			"Check the browser, caches, configuration, vault, profiles and background service.\nExit status 1 when a check fails.\n\n"+
			"With --stealth, start the browser a session of this configuration would get (same binary, launch\n"+
			"flags, persona and stealth setup, in a temporary profile removed afterwards; headless unless\n"+
			"--headed) and run the built-in detection suite against it on a local test site; nothing is\n"+
			"fetched from other sites. Prints pass/fail counts per check group and every failed check.\n"+
			"--record-dom also records every page as DOM recording does and adds the recording checks.\n"+
			"Exit status 0 when no check fails apart from known limitations, 1 when one does, 2 when the\n"+
			"browser cannot be started or the run cannot finish.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return usageCode(err)
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	if !*stealthOut {
		set := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "headed" || f.Name == "timeout" || f.Name == "record-dom" {
				set = f.Name
			}
		})
		if set != "" {
			fmt.Fprintf(stderr, "doctor: --%s needs --stealth\n", set)
			return 2
		}
	}
	if *stealthOut {
		if *timeout <= 0 {
			fmt.Fprintln(stderr, "doctor: --timeout must be positive")
			return 2
		}
		return runDoctorStealth(env, *headed, *recordDOM, *timeout, *jsonOut, stdout, stderr)
	}
	rep := doctorReport{OK: true, Version: version, OS: goruntime.GOOS + "/" + goruntime.GOARCH}
	add := func(c doctorCheck) {
		if c.Status == checkFail {
			rep.OK = false
		}
		rep.Checks = append(rep.Checks, c)
	}

	dirs, derr := env.dirs()
	cfg, cfgCheck := doctorConfig(env, dirs)
	add(cfgCheck)
	if derr != nil {
		add(doctorCheck{Name: "directories", Status: checkFail, Summary: derr.Error()})
		return printDoctor(rep, *jsonOut, stdout)
	}

	bin, bc := doctorBrowser(env, cfg, dirs)
	add(bc)
	add(doctorLibraries(bin))
	add(doctorCfT(env, cfg, dirs))
	add(doctorVault(dirs))
	add(doctorProfiles(dirs))
	add(doctorDaemon(env, cfg, dirs))
	add(doctorGeo(cfg, dirs))
	add(doctorDisplay(env, cfg))
	add(doctorPool(env, cfg, dirs))
	add(doctorUpdate(cfg, dirs))
	if c, ok := doctorRemote(cfg, dirs); ok {
		add(c)
	}
	return printDoctor(rep, *jsonOut, stdout)
}

func printDoctor(rep doctorReport, asJSON bool, w io.Writer) int {
	code := 0
	if !rep.OK {
		code = 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(w, string(b))
		return code
	}
	for _, c := range rep.Checks {
		fmt.Fprintf(w, "%-5s %-10s %s\n", strings.ToUpper(c.Status), c.Name, c.Summary)
	}
	if rep.OK {
		fmt.Fprintln(w, "\nno problem found")
	} else {
		fmt.Fprintln(w, "\nsome checks failed")
	}
	return code
}

// doctorConfig loads the configuration; with an unusable one the other checks use the defaults.
func doctorConfig(env doctorEnv, dirs config.Dirs) (config.Config, doctorCheck) {
	c := doctorCheck{Name: "config"}
	loaded, err := env.load()
	if err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return config.Default(dirs), c
	}
	if err := loaded.Config.Validate(); err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return config.Default(dirs), c
	}
	c.Status, c.Summary = checkOK, "valid"
	if loaded.File != "" {
		c.Summary += " (" + loaded.File + ")"
	} else {
		c.Summary += " (defaults; no config file)"
	}
	c.Details = map[string]any{"file": loaded.File}
	if len(loaded.Warnings) > 0 {
		c.Status = checkWarn
		c.Details["warnings"] = loaded.Warnings
		c.Summary += "; " + strings.Join(loaded.Warnings, "; ")
	}
	return loaded.Config, c
}

// doctorBrowser runs discovery as a session would, but never downloads.
func doctorBrowser(env doctorEnv, cfg config.Config, dirs config.Dirs) (browser.Binary, doctorCheck) {
	c := doctorCheck{Name: "browser"}
	b := cfg.Browser
	b.AutoInstall = false
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	discover := env.discover
	if discover == nil {
		discover = func(ctx context.Context, b config.Browser, cache string) (browser.Binary, []string, error) {
			return runtime.Discover(ctx, b, cache, env.cft)
		}
	}
	bin, warnings, err := discover(ctx, b, dirs.Cache)
	c.Details = map[string]any{"source_setting": cmp.Or(b.Source, "auto"), "min_major": browser.MinChromeMajor}
	if err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return bin, c
	}
	c.Status = checkOK
	c.Summary = fmt.Sprintf("%s %s (%s) at %s", bin.Channel, bin.Version, bin.Source, bin.Path)
	c.Details["path"], c.Details["version"], c.Details["major"] = bin.Path, bin.Version, bin.Major
	c.Details["channel"], c.Details["source"] = string(bin.Channel), string(bin.Source)
	if bin.Major > 0 && bin.Major < browser.MinChromeMajor {
		c.Status = checkFail
		c.Summary += fmt.Sprintf("; version %d is older than the minimum supported %d", bin.Major, browser.MinChromeMajor)
	}
	if bin.Warning != "" || len(warnings) > 0 {
		if c.Status == checkOK {
			c.Status = checkWarn
		}
		w := append([]string{}, warnings...)
		if bin.Warning != "" {
			w = append(w, bin.Warning)
		}
		c.Details["warnings"] = w
		c.Summary += "; " + strings.Join(w, "; ")
	}
	return bin, c
}

// doctorLibraries lists the shared libraries a Linux browser needs and the system lacks.
func doctorLibraries(bin browser.Binary) doctorCheck {
	c := doctorCheck{Name: "libraries"}
	if bin.Path == "" {
		c.Status, c.Summary = checkSkip, "no browser to check"
		return c
	}
	if goruntime.GOOS != "linux" {
		c.Status, c.Summary = checkSkip, "only checked on Linux"
		return c
	}
	missing, err := cft.MissingLibraries(bin.Path)
	switch {
	case err != nil:
		c.Status, c.Summary = checkWarn, "could not be checked: "+err.Error()
	case len(missing) > 0:
		c.Status, c.Summary = checkFail, "missing: "+strings.Join(missing, ", ")+" (install them with the package manager)"
		c.Details = map[string]any{"missing": missing}
	default:
		c.Status, c.Summary = checkOK, "all shared libraries found"
	}
	return c
}

// doctorCfT reads the Chrome for Testing cache without touching the network.
func doctorCfT(env doctorEnv, cfg config.Config, dirs config.Dirs) doctorCheck {
	c := doctorCheck{Name: "cft", Details: map[string]any{"dir": runtime.CfTDir(dirs.Cache), "auto_install": cfg.Browser.AutoInstall}}
	if _, err := os.Lstat(runtime.CfTDir(dirs.Cache)); errors.Is(err, fs.ErrNotExist) {
		// Opening the cache would create it; doctor changes nothing.
		c.Details["builds"] = []string{}
		if cfg.Browser.Source == "cft" {
			c.Status, c.Summary = checkFail, "no build cached and browser.source is cft: run `reya-browser browser install`"
		} else {
			c.Status, c.Summary = checkOK, "no build cached (only needed without an installed Chrome)"
		}
		return c
	}
	m, err := runtime.NewCfT(dirs.Cache, true, env.cft)
	if err != nil {
		c.Status, c.Summary = checkWarn, "the cache cannot be used: "+err.Error()
		return c
	}
	all, err := m.List()
	if err != nil {
		c.Status, c.Summary = checkWarn, "the cache cannot be read: "+err.Error()
		return c
	}
	versions := make([]string, 0, len(all))
	for _, in := range all {
		versions = append(versions, in.Version)
	}
	c.Details["builds"] = versions
	switch {
	case len(all) == 0 && cfg.Browser.Source == "cft":
		c.Status, c.Summary = checkFail, "no build cached and browser.source is cft: run `reya-browser browser install`"
	case len(all) == 0:
		c.Status, c.Summary = checkOK, "no build cached (only needed without an installed Chrome)"
	default:
		c.Status, c.Summary = checkOK, fmt.Sprintf("%d build(s): %s", len(all), strings.Join(versions, ", "))
	}
	return c
}

// doctorVault says whether a vault exists and where its key would come from. It does not unlock
// it (that may ask the OS keyring).
func doctorVault(dirs config.Dirs) doctorCheck {
	dir := runtime.VaultDir(dirs)
	c := doctorCheck{Name: "vault", Details: map[string]any{"dir": dir}}
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		c.Status, c.Summary = checkOK, "no vault yet (`reya-browser secret add` creates one)"
		c.Details["present"] = false
		return c
	}
	if err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return c
	}
	c.Details["present"] = true
	if !fi.IsDir() {
		c.Status, c.Summary = checkFail, dir+" is not a directory"
		return c
	}
	var keys []string
	if os.Getenv(vault.EnvKey) != "" {
		keys = append(keys, "environment ("+vault.EnvKey+")")
	}
	if p := os.Getenv(vault.EnvKeyFile); p != "" {
		if _, err := os.Stat(p); err != nil {
			c.Status, c.Summary = checkFail, vault.EnvKeyFile+" names a file that cannot be read"
			return c
		}
		keys = append(keys, "key file ("+vault.EnvKeyFile+")")
	}
	keys = append(keys, "OS keyring")
	c.Details["key_sources"] = keys
	c.Status, c.Summary = checkOK, "present; key from "+strings.Join(keys, ", then ")+" (not unlocked by doctor)"
	if osperm.TooOpen(dir, fi, 0o077) {
		c.Status, c.Summary = checkWarn, fmt.Sprintf("present, but %s is accessible to other users (%s)", dir, describeOpen(fi))
	}
	return c
}

// describeOpen says what makes fi open to others: "mode 755" on Unix, the access list on Windows.
func describeOpen(fi fs.FileInfo) string {
	if goruntime.GOOS == "windows" {
		return osperm.Describe(fi)
	}
	return fmt.Sprintf("mode %o", fi.Mode().Perm())
}

// doctorProfiles checks that the profile folders are private to the user.
func doctorProfiles(dirs config.Dirs) doctorCheck {
	root := filepath.Join(dirs.Data, "profiles")
	c := doctorCheck{Name: "profiles", Details: map[string]any{"dir": root}}
	fi, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		c.Status, c.Summary = checkOK, "no profile yet"
		c.Details["count"] = 0
		return c
	}
	if err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return c
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		c.Status, c.Summary = checkFail, root+" is not a plain directory"
		return c
	}
	var open []string
	if osperm.TooOpen(root, fi, 0o022) {
		open = append(open, root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		c.Status, c.Summary = checkFail, err.Error()
		return c
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		n++
		for _, p := range []string{filepath.Join(root, e.Name()), filepath.Join(root, e.Name(), "user-data")} {
			if fi, err := os.Lstat(p); err == nil && osperm.TooOpen(p, fi, 0o077) {
				open = append(open, fmt.Sprintf("%s (%s)", p, describeOpen(fi)))
			}
		}
	}
	c.Details["count"] = n
	if len(open) > 0 {
		c.Status, c.Summary = checkWarn, "accessible to other users: "+strings.Join(open, ", ")+" (chmod 700)"
		c.Details["open"] = open
		return c
	}
	c.Status, c.Summary = checkOK, fmt.Sprintf("%d profile(s), private", n)
	return c
}

// doctorDaemon says whether the background service runs and answers.
func doctorDaemon(env doctorEnv, cfg config.Config, dirs config.Dirs) doctorCheck {
	c := doctorCheck{Name: "daemon"}
	running, h := env.running(cfg, dirs)
	c.Details = map[string]any{"running": running}
	switch {
	case !running:
		c.Status, c.Summary = checkOK, "not running (`reya-browser start` starts it)"
	case h == nil:
		c.Status, c.Summary = checkWarn, "running but not answering (see `reya-browser status`)"
	default:
		c.Status, c.Summary = checkOK, fmt.Sprintf("running, pid %d, version %s", h.PID, h.Version)
		c.Details["pid"], c.Details["version"] = h.PID, h.Version
		if h.Sessions != nil {
			c.Details["sessions"] = *h.Sessions
			c.Summary += fmt.Sprintf(", %d session(s)", *h.Sessions)
		}
		if h.Version != version {
			c.Status = checkWarn
			c.Summary += fmt.Sprintf("; this command is version %s: restart the service", version)
		}
	}
	return c
}

// doctorGeo reports the country database without fetching it.
func doctorGeo(cfg config.Config, dirs config.Dirs) doctorCheck {
	mode := cmp.Or(cfg.Geo.Mode, "auto")
	c := doctorCheck{Name: "geo", Details: map[string]any{"mode": mode}}
	if mode == "off" {
		c.Status, c.Summary = checkSkip, "off (geo.mode)"
		return c
	}
	p, err := geo.New(runtime.GeoOptions(dirs.Cache, mode, cfg.Geo.URL))
	if err != nil {
		c.Status, c.Summary = checkWarn, err.Error()
		return c
	}
	defer p.Close()
	// What is in the cache, read from its metadata: doctor neither downloads nor writes.
	st := p.Cached()
	c.Details["path"] = st.Path
	if st.Release == "" {
		if mode == "offline" {
			c.Status, c.Summary = checkWarn, "no country database and geo.mode is offline: proxied sessions keep the host's time zone"
		} else {
			c.Status, c.Summary = checkOK, "not downloaded yet; fetched on the first proxied session"
		}
		return c
	}
	c.Details["release"], c.Details["rows"], c.Details["stale"] = st.Release, st.Rows, st.Stale
	c.Status, c.Summary = checkOK, fmt.Sprintf("release %s, %d rows. %s", st.Release, st.Rows, geo.Attribution)
	if st.Stale {
		c.Status = checkWarn
		c.Summary = fmt.Sprintf("release %s is stale (not confirmed within the refresh interval)", st.Release)
	}
	return c
}

// displayProbe is what the display check reads.
type displayProbe struct {
	goos    string
	native  display.Native
	xvfb    string // the Xvfb executable; "" when there is none
	version string // its version, when it said
}

// probeDisplay looks for a display and for Xvfb. It starts nothing: Xvfb is only asked for its
// version.
func probeDisplay(config.Config) displayProbe {
	p := displayProbe{goos: goruntime.GOOS, native: display.Detect()}
	if p.goos != "linux" {
		return p
	}
	if x, err := display.FindXvfb(""); err == nil {
		p.xvfb = x
		p.version = display.XvfbVersion(context.Background(), x)
	}
	return p
}

// doctorDisplay says which display headed sessions would use.
func doctorDisplay(env doctorEnv, cfg config.Config) doctorCheck {
	probe := env.display
	if probe == nil {
		probe = probeDisplay
	}
	p := probe(cfg)
	mode := cmp.Or(cfg.Display.Mode, display.ModeAuto)
	c := doctorCheck{Name: "display", Status: checkOK, Details: map[string]any{"mode": mode, "native": p.native}}
	if p.goos != "linux" {
		c.Summary = p.native.String()
		return c
	}
	xvfb := "Xvfb"
	if p.xvfb != "" {
		c.Details["xvfb"], c.Details["xvfb_version"] = p.xvfb, p.version
		if p.version != "" {
			xvfb += " " + p.version
		}
		xvfb += " at " + p.xvfb
	}
	// A headed session is what needs a display: one asked for by browser.headless = false, or
	// every session with display.mode virtual.
	headed := cfg.Browser.Headless == "false" || mode == display.ModeVirtual
	switch {
	case p.native.Found() && mode != display.ModeVirtual:
		c.Summary = p.native.String() + " found"
		if p.xvfb != "" {
			c.Summary += "; " + xvfb + " is installed too"
		}
	case mode == display.ModeOff || mode == display.ModeNative:
		c.Status, c.Summary = checkWarn, p.native.String()+" and display.mode is "+mode+": headed sessions cannot start (headless ones can)"
		if headed {
			c.Status = checkFail
		}
	case p.xvfb != "":
		if mode == display.ModeVirtual {
			c.Summary = "display.mode is virtual: sessions run on virtual displays from " + xvfb
		} else {
			c.Summary = p.native.String() + "; headed sessions get a virtual display from " + xvfb
		}
	default:
		c.Status = checkWarn
		if headed {
			c.Status = checkFail
		}
		c.Summary = p.native.String() + ", and Xvfb is not installed: headed sessions cannot start. " +
			display.InstallHint() + ", or use headless sessions"
	}
	return c
}
