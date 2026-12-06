package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/detect"
)

// defaultStealthTimeout bounds a whole `doctor --stealth` run: start, probes and shutdown. A run
// takes about half a minute on a laptop.
const defaultStealthTimeout = 5 * time.Minute

// maxShown bounds the evidence and notes printed per failed check.
const maxShown = 300

// stealthReport is what `doctor --stealth --json` prints.
type stealthReport struct {
	// OK is true when no check failed apart from the known limitations.
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	// Mode is headless or headed.
	Mode    string         `json:"mode"`
	Browser stealthBrowser `json:"browser"`
	// Notes say where this run differs from the sessions the configuration would start.
	Notes []string `json:"notes,omitempty"`
	// Error says why the run could not be completed (exit status 2); no report then.
	Error    string           `json:"error,omitempty"`
	Groups   []stealthGroup   `json:"groups"`
	Failures []stealthFailure `json:"failures"`
	// Report is the detection suite's own report: every check with its evidence, and the audit
	// of the protocol calls made during the run.
	Report *detect.Report `json:"report,omitempty"`
}

type stealthBrowser struct {
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Channel string `json:"channel,omitempty"`
	Source  string `json:"source,omitempty"`
}

// stealthGroup counts one family of checks.
type stealthGroup struct {
	Group  string `json:"group"`
	Status string `json:"status"` // ok, warn (only known limitations failed) or fail
	Pass   int    `json:"pass"`
	Fail   int    `json:"fail"`
	Known  int    `json:"known"`
	NA     int    `json:"n_a"`
}

// stealthFailure is one failed check.
type stealthFailure struct {
	ID       string `json:"id"`
	Group    string `json:"group"`
	Observed string `json:"observed"`
	Note     string `json:"note,omitempty"`
	// Expected marks a known limitation of the product (the suite's own table of expected
	// failures); Reason says why it fails.
	Expected bool   `json:"expected"`
	Reason   string `json:"reason,omitempty"`
}

// stealthStartError is a browser that could not be started.
type stealthStartError struct{ err error }

func (e stealthStartError) Error() string { return e.err.Error() }
func (e stealthStartError) Unwrap() error { return e.err }

// runDetect starts the browser with o, runs the detection suite once and stops it. The browser and
// its profile are gone when it returns, whatever happened.
func runDetect(ctx context.Context, o detect.Options) (*detect.Report, error) {
	h, err := detect.Start(ctx, o)
	if err != nil {
		return nil, stealthStartError{err}
	}
	defer h.Close()
	return h.Run(ctx)
}

// runDoctorStealth runs the built-in detection suite against the browser a session of this
// configuration would get: the same binary, launch flags, persona and identity hook, input
// driver and protocol policy, in a temporary profile removed afterwards. Everything is served
// by the suite's own local site; nothing is fetched from the network.
func runDoctorStealth(env doctorEnv, headed, recordDOM bool, timeout time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	rep := stealthReport{Version: version, Mode: "headless", Groups: []stealthGroup{}, Failures: []stealthFailure{}}
	if headed {
		rep.Mode = "headed"
	}
	fail := func(msg string) int {
		rep.OK, rep.Error = false, msg
		if asJSON {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Fprintln(stdout, string(b))
		} else {
			fmt.Fprintln(stderr, "doctor --stealth: "+msg)
		}
		return 2
	}

	dirs, err := env.dirs()
	if err != nil {
		return fail(err.Error())
	}
	cfg, cc := doctorConfig(env, dirs)
	if cc.Status == checkFail {
		return fail("the configuration cannot be used: " + cc.Summary)
	}
	bin, bc := doctorBrowser(env, cfg, dirs)
	rep.Browser = stealthBrowser{Path: bin.Path, Version: bin.Version, Channel: string(bin.Channel), Source: string(bin.Source)}
	if bc.Status == checkFail {
		return fail("no browser to check: " + bc.Summary)
	}
	rep.Notes = stealthNotes(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	// Deferred first, so a second Ctrl-C during the clean-up below is still caught and the
	// clean-up finishes.
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	root, err := os.MkdirTemp("", "reya-doctor-stealth-")
	if err != nil {
		return fail("cannot make a temporary directory: " + err.Error())
	}
	defer os.RemoveAll(root)

	// A persona of its own, never stored, as a session without a profile gets: on the real
	// display when it can be read, as a session's is.
	do := stealth.DeriveOptions{Engine: bin.Engine, ChromeMajor: bin.Major}
	if sc, ok := stealth.HostScreen(ctx); ok {
		do.Screen = &sc
	}
	persona, err := stealth.Derive(stealth.DetectHost(), do)
	if err != nil {
		return fail("no persona can be made for this browser: " + err.Error())
	}
	mode, err := input.ParseMode(cfg.Input.Mode)
	if err != nil {
		mode = input.DefaultMode
	}
	o := detect.Options{
		BrowserPath: bin.Path,
		Headless:    !headed,
		Persona:     persona,
		WorkDir:     filepath.Join(root, "work"),
		InputMode:   mode,
		RecordDOM:   recordDOM,
	}
	if bin.Version != "" && bin.Channel != "" {
		o.Browser = stealth.BrowserInfo{Version: bin.Version, Brand: stealth.BrandForChannel(string(bin.Channel))}
	}
	if headed {
		lease, release, err := stealthDisplay(ctx, cfg, persona, filepath.Join(root, "display"))
		if err != nil {
			return fail("cannot run headed: " + err.Error())
		}
		defer release()
		o.Display = lease
	}

	run := env.stealthRun
	if run == nil {
		run = runDetect
	}
	if !asJSON {
		fmt.Fprintf(stderr, "running the detection suite in a %s browser (up to %s)...\n", rep.Mode, timeout)
	}
	dr, err := run(ctx, o)
	switch {
	case err == nil && dr != nil:
		// A finished report stands even if the limit or a signal arrived during shutdown.
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fail(fmt.Sprintf("the run did not finish within %s and was stopped (use --timeout for a longer limit)", timeout))
	case errors.Is(ctx.Err(), context.Canceled):
		return fail("interrupted; the browser was stopped and its temporary profile removed")
	case err != nil:
		var se stealthStartError
		if errors.As(err, &se) {
			return fail("the browser could not be started: " + se.err.Error())
		}
		return fail("the detection run failed: " + err.Error())
	}
	if dr == nil || len(dr.Checks) == 0 {
		return fail("the detection run reported no checks")
	}
	return printStealth(fillStealth(rep, dr), asJSON, stdout)
}

// stealthNotes says where the run differs from the sessions this configuration starts.
func stealthNotes(cfg config.Config) []string {
	var notes []string
	if !cfg.Stealth.Identity {
		notes = append(notes, "stealth.identity is off: sessions start without a persona, but this run applies one, "+
			"so your sessions can look more automated than this report says")
	}
	if goruntime.GOOS == "windows" && cfg.Stealth.Identity {
		notes = append(notes, "on Windows Chrome takes no time zone from the environment, so the persona's time zone is set "+
			"per page and frame; a worker running alone in a browser process no page has prepared keeps this machine's zone")
	}
	if cfg.Proxy.Default != "" {
		notes = append(notes, "proxy.default is set: this run does not use it (it reaches no network), "+
			"so the proxy country's time zone and language are not applied")
	}
	return notes
}

// stealthDisplay finds the display a headed run uses: the desktop's, or on Linux without one a
// virtual display (Xvfb) as display.* configures for sessions. It fails when a headed browser
// cannot open a window here.
func stealthDisplay(ctx context.Context, cfg config.Config, p *stealth.Persona, dir string) (*display.Lease, func(), error) {
	nothing := func() {}
	if goruntime.GOOS != "linux" {
		return nil, nothing, nil
	}
	mode := cmp.Or(cfg.Display.Mode, display.ModeAuto)
	if mode == display.ModeOff {
		if n := display.Detect(); !n.Found() {
			return nil, nothing, fmt.Errorf("%s and display.mode is off", n)
		}
		return nil, nothing, nil
	}
	o := display.Options{Mode: mode, Depth: cfg.Display.Depth, Dir: dir}
	if w, h, ok := cfg.Display.FixedSize(); ok {
		o.Size = display.Size{Width: w, Height: h}
	}
	m, err := display.New(o)
	if err != nil {
		return nil, nothing, err
	}
	l, err := m.Acquire(ctx, display.Request{Session: "doctor", Screen: display.Size{Width: p.Screen.Width, Height: p.Screen.Height}})
	if err != nil {
		m.Close()
		return nil, nothing, err
	}
	return l, func() {
		if l != nil {
			l.Release()
		}
		m.Close()
	}, nil
}

// expectedFailure is detect.ExpectedFailure; a test may replace it.
var expectedFailure = detect.ExpectedFailure

// fillStealth counts the report's checks by group and lists its failures, each marked as a known
// limitation when the suite expects it to fail in this mode on this OS.
func fillStealth(rep stealthReport, dr *detect.Report) stealthReport {
	rep.Report = dr
	rep.Mode = cmp.Or(dr.Mode, rep.Mode)
	rep.OK = true
	idx := map[string]int{}
	for _, c := range dr.Checks {
		i, ok := idx[c.Group]
		if !ok {
			i = len(rep.Groups)
			idx[c.Group] = i
			rep.Groups = append(rep.Groups, stealthGroup{Group: c.Group, Status: checkOK})
		}
		g := &rep.Groups[i]
		switch c.Status {
		case detect.Pass:
			g.Pass++
		case detect.Fail:
			g.Fail++
			reason, expected := expectedFailure(dr.Mode, dr.OS, c.ID)
			rep.Failures = append(rep.Failures, stealthFailure{ID: c.ID, Group: c.Group, Observed: c.Evidence, Note: c.Note,
				Expected: expected, Reason: reason})
			switch {
			case !expected:
				g.Status, rep.OK = checkFail, false
			case g.Status == checkOK:
				g.Status = checkWarn
			}
		case detect.Known:
			g.Known++
		default:
			g.NA++
		}
	}
	return rep
}

// printStealth prints the report and returns the exit status: 0 when no check failed apart from
// the known limitations, 1 otherwise.
func printStealth(rep stealthReport, asJSON bool, w io.Writer) int {
	code := 0
	if !rep.OK {
		code = 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(w, string(b))
		return code
	}
	dr := rep.Report
	fmt.Fprintf(w, "%s, %s, on %s\n", cmp.Or(dr.Browser, rep.Browser.Version), rep.Mode, dr.OS)
	fmt.Fprintf(w, "browser %s\n", rep.Browser.Path)
	p := dr.Persona
	fmt.Fprintf(w, "persona: language %s, time zone %s, screen %s, window %s\n", cmp.Or(p.Locale, "of the host"),
		cmp.Or(p.Timezone, "of the host"), p.Screen, p.Window)
	for _, n := range rep.Notes {
		fmt.Fprintln(w, "note: "+n)
	}
	fmt.Fprintln(w)
	for _, g := range rep.Groups {
		s := fmt.Sprintf("%d passed, %d failed", g.Pass, g.Fail)
		if g.Known > 0 {
			s += fmt.Sprintf(", %d accepted tell(s)", g.Known)
		}
		if g.NA > 0 {
			s += fmt.Sprintf(", %d not applicable", g.NA)
		}
		fmt.Fprintf(w, "%-5s %-12s %s\n", strings.ToUpper(g.Status), g.Group, s)
	}
	unexpected := 0
	if len(rep.Failures) > 0 {
		fmt.Fprintln(w, "\nfailed checks:")
		for _, f := range rep.Failures {
			kind := "UNEXPECTED"
			if f.Expected {
				kind = "known limitation"
			} else {
				unexpected++
			}
			fmt.Fprintf(w, "  %s (%s)\n", f.ID, kind)
			fmt.Fprintf(w, "    observed: %s\n", oneLine(f.Observed, maxShown))
			if f.Note != "" {
				fmt.Fprintf(w, "    why: %s\n", oneLine(f.Note, maxShown))
			}
			if f.Reason != "" {
				fmt.Fprintf(w, "    known because: %s\n", oneLine(f.Reason, maxShown))
			}
		}
	}
	var known []detect.Check
	for _, c := range dr.Checks {
		if c.Status == detect.Known {
			known = append(known, c)
		}
	}
	if len(known) > 0 {
		fmt.Fprintln(w, "\naccepted tells (documented limitations of this mode, not failures):")
		for _, c := range known {
			fmt.Fprintf(w, "  %s: %s\n", c.ID, oneLine(cmp.Or(c.Note, c.Evidence), maxShown))
		}
	}
	fmt.Fprintln(w)
	switch {
	case unexpected > 0:
		fmt.Fprintf(w, "%d check(s) failed unexpectedly: pages can tell this browser is automated\n", unexpected)
	case len(rep.Failures) > 0:
		fmt.Fprintf(w, "no unexpected failure (%d known limitation(s))\n", len(rep.Failures))
	default:
		fmt.Fprintln(w, "no check failed")
	}
	return code
}
