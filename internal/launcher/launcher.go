// Package launcher starts a Chromium-family browser and connects to it over
// --remote-debugging-pipe.
//
// Launch builds the command line with package browser's flag set, starts the
// process in its own process group with the two CDP pipes on file descriptors
// 3 and 4, keeps the last 64 KiB of the browser's output, and completes a
// handshake (Browser.getVersion) before it returns. A browser that exits or
// stays silent during start-up becomes a classified error (missing shared
// libraries, sandbox restrictions, no display, timeout) with a hint the agent
// can act on.
//
// Browser.Close ends the browser: Browser.close over CDP, then SIGTERM and
// SIGKILL to its process group, then a sweep of leftover processes by
// user-data-dir (package proc), and finally removal of an ephemeral profile
// once every process is confirmed gone.
//
// Process-group signals are only sent while the browser's main process has not
// been reaped, so a reused process id can never receive them; leftovers after
// that are found by the identity-checked sweep.
package launcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// Defaults for Options and CloseOptions.
const (
	// DefaultStartTimeout bounds the time from starting the process to the
	// first CDP reply.
	DefaultStartTimeout = 30 * time.Second
	// DefaultCloseGrace is how long Close waits for the browser to exit after
	// Browser.close.
	DefaultCloseGrace = 5 * time.Second
	// DefaultTermGrace is how long Close waits after SIGTERM.
	DefaultTermGrace = 3 * time.Second
	// DefaultKillGrace is how long Close waits after SIGKILL.
	DefaultKillGrace = 5 * time.Second
	// StderrTailBytes is how much of the browser's output is kept.
	StderrTailBytes = 64 << 10
)

// Transport names reported by Browser.Transport.
const TransportPipe = "pipe"

// Options configures Launch.
type Options struct {
	// Path is the browser executable, normally from browser.Resolve. It must
	// come from the operator (configuration or discovery), never from an
	// agent. Required.
	Path string
	// Engine is the engine name, for reports and run records. Empty means
	// "chrome".
	Engine string
	// Session names the owning session; it is used in the name of an
	// ephemeral profile directory.
	Session string

	// UserDataDir is the absolute profile directory. Empty means a fresh
	// ephemeral directory under EphemeralRoot, removed by Close.
	UserDataDir string
	// EphemeralRoot is the directory ephemeral profiles are created in (the
	// daemon's <data>/tmp). Required when UserDataDir is empty.
	EphemeralRoot string
	// RemoveUserDataDir makes Close remove UserDataDir once every browser
	// process is confirmed gone. It is implied for ephemeral profiles. Use it
	// when relaunching into an ephemeral profile created by an earlier launch.
	// Launch refuses it unless UserDataDir lies strictly inside EphemeralRoot
	// or one of ManagedRoots.
	RemoveUserDataDir bool

	// Headless launches with --headless=new.
	Headless bool
	// Window is the window size; zero means browser.DefaultWindow.
	Window browser.Size
	// Position is the window position (headful only).
	Position *browser.Point
	// RealKeychain uses the OS keychain instead of the mock keychain / basic
	// password store. It must stay the same for the life of a profile.
	RealKeychain bool
	// ExtraArgs are operator-supplied switches, validated against the
	// never-add list unless AllowUnsafeArgs.
	ExtraArgs       []string
	AllowUnsafeArgs bool
	// EngineArgs are switches added by trusted code (the stealth layer and
	// engine adapters), appended after the base set without validation.
	EngineArgs []string
	// Env holds extra environment entries (KEY=value) for the browser process
	// only. Secrets belong here, never in the command line.
	Env []string
	// UnsetEnv names variables taken out of the inherited environment before Env is added (a
	// virtual display's launch drops the Wayland variables and the session's own display).
	UnsetEnv []string

	// StartTimeout bounds start-up until the first CDP reply. Zero means
	// DefaultStartTimeout.
	StartTimeout time.Duration
	// MaxMessage bounds one incoming CDP message. Zero means
	// cdp.DefaultMaxMessage.
	MaxMessage int
	// CDP configures the connection (policy, audit log, notices).
	CDP cdp.Options
	// Transport, if set, is given the connection's transport and returns the one to use in its
	// place (tests: the order in which the browser's messages arrive).
	Transport func(cdp.Transport) cdp.Transport

	// ManagedRoots are the directories whose profiles Reya Browser manages.
	// Close sweeps leftover processes by user-data-dir, and removes a
	// profile, only when it lies inside one of them (or inside
	// EphemeralRoot). Launch refuses roots that are too wide (see
	// CheckManagedRoot); a profile outside every root is never reported as
	// confirmed gone, because nothing could be swept.
	ManagedRoots []string

	// InUse, if set, is called with Path just before the browser starts; the
	// release it returns is called once the browser process has exited, or
	// at once when it does not start. An error refuses the launch. The
	// browser cache uses it to keep a build from being removed while a
	// browser runs from it.
	InUse func(path string) (release func(), err error)

	// Host overrides host detection for the flag set (tests).
	Host browser.HostInfo
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Version is the browser's answer to Browser.getVersion.
type Version struct {
	Product   string `json:"product"`
	Protocol  string `json:"protocol"`
	Revision  string `json:"revision"`
	UserAgent string `json:"user_agent"`
	JSVersion string `json:"js_version"`
}

// Exit describes how the browser's main process ended.
type Exit struct {
	// Code is the exit status, or -1 when a signal ended the process.
	Code int `json:"exit_code"`
	// Signal names the signal that ended the process ("killed",
	// "terminated", …), or is empty.
	Signal string `json:"signal,omitempty"`
	// Requested is true when Close had been called before the process
	// ended.
	Requested bool `json:"requested"`
	// At is when the end was observed.
	At time.Time `json:"at"`
}

// String renders the exit like os.ProcessState does: "exit status 1" or
// "signal: killed".
func (e Exit) String() string {
	if e.Signal != "" {
		return "signal: " + e.Signal
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

// Browser is a running browser started by Launch.
type Browser struct {
	opts       Options
	log        *slog.Logger
	p          *process
	conn       *cdp.Conn
	udd        string
	removeUDD  bool
	ephemeral  bool
	args       []string
	warnings   []string
	version    Version
	startedAt  time.Time
	sweepRoots []string

	closeMu     sync.Mutex
	closeReport *CloseReport
	closeErr    error
	closing     atomic.Bool
	// endedBy is how stop ended the main process, kept for a later Close that confirms what the
	// first could not. trace is what the first Close saw, for its error message.
	endedBy proc.EndedBy
	trace   closeTrace
}

// Launch starts the browser and returns once it has answered
// Browser.getVersion. On failure nothing is left running and an ephemeral
// profile is removed.
func Launch(ctx context.Context, o Options) (_ *Browser, err error) {
	began := time.Now()
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if o.Path == "" {
		return nil, action.New(browser.CodeArgInvalid, "no browser executable was given",
			"Resolve a browser first (browser.Resolve) or set REYA_BROWSER_CHROME_PATH.")
	}
	if o.Engine == "" {
		o.Engine = browser.EngineChrome
	}
	udd, removeUDD, ephemeral, err := prepareUserDataDir(o)
	if err != nil {
		return nil, err
	}
	// Until the process starts, a failed launch removes a profile it created
	// (nothing can be using it). After that, only Close removes it, once every
	// process is confirmed gone.
	started := false
	defer func() {
		if err != nil && ephemeral && !started {
			b := &Browser{udd: udd, sweepRoots: removalRoots(o)}
			if rerr := b.removeProfile(); rerr != nil {
				log.Warn("could not remove the ephemeral profile", "dir", udd, "err", rerr)
			}
		}
	}()

	host := o.Host
	if host.GOOS == "" {
		host = browser.DetectHost()
	}
	flags, err := browser.BuildFlags(browser.FlagOptions{
		UserDataDir: udd, Headless: o.Headless, Window: o.Window, Position: o.Position,
		RealKeychain: o.RealKeychain, ExtraArgs: o.ExtraArgs, AllowUnsafeArgs: o.AllowUnsafeArgs, Host: host,
	})
	if err != nil {
		return nil, err
	}
	// Engine switches may repeat a list switch of the base set; Chrome would keep only the last.
	args := browser.MergeListSwitches(append(slices.Clone(flags.Args), o.EngineArgs...))
	env := append(withoutEnv(InheritedEnv(os.Environ()), o.UnsetEnv), o.Env...)
	if err := checkDisplay(host.GOOS, o.Headless, env); err != nil {
		return nil, err
	}

	release := func() {}
	if o.InUse != nil {
		rel, uerr := o.InUse(o.Path)
		if uerr != nil {
			return nil, action.Wrap(uerr, browser.CodeLaunchFailed, "the browser cannot be started: "+uerr.Error(),
				"Retry; a cached build being removed is installed again with `reya-browser browser install`.")
		}
		if rel != nil {
			release = sync.OnceFunc(rel)
		}
	}
	// A request that has already ended gets no browser: starting one only to stop it again
	// would report a browser that did not answer, when it was never given the time to.
	if cerr := ctx.Err(); cerr != nil {
		release()
		return nil, launchEnded(cerr, time.Since(began), 0, false)
	}
	p, err := startProcess(o.Path, args, env)
	if err != nil {
		release()
		return nil, action.Wrap(err, browser.CodeLaunchFailed,
			fmt.Sprintf("could not start the browser %s: %v", o.Path, err),
			"Check that the browser path points at an executable Chrome or Chromium binary.")
	}
	started = true
	go func() {
		<-p.done
		release()
	}()
	var transport cdp.Transport = cdp.NewPipeTransport(p.fromBrowser, p.toBrowser, cdp.PipeOptions{MaxMessage: o.MaxMessage})
	if o.Transport != nil {
		transport = o.Transport(transport)
	}
	b := &Browser{
		opts: o, log: log, p: p, conn: cdp.NewConn(transport, o.CDP),
		udd: udd, removeUDD: removeUDD, ephemeral: ephemeral,
		args: args, warnings: flags.Warnings, startedAt: time.Now(),
	}
	b.sweepRoots = removalRoots(o)
	log.Info("browser started", "pid", p.pid, "path", o.Path, "user_data_dir", udd, "headless", o.Headless)

	if err := b.handshake(ctx, time.Since(began)); err != nil {
		// Kill at once. Close removes an ephemeral profile only once every
		// process is confirmed gone.
		_, _ = b.Close(context.WithoutCancel(ctx), CloseOptions{Kill: true})
		return nil, err
	}
	return b, nil
}

// launchEnded is the error of a launch stopped by its caller's context rather than by the
// browser: before is how long the launch had run before the browser process was started, waited
// how long the browser was then given to answer, and started whether a process was started at
// all. A deadline keeps the launch-timeout code, with a message that does not blame the browser.
func launchEnded(cause error, before, waited time.Duration, started bool) error {
	if !errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("browser launch cancelled: %w", cause)
	}
	msg := fmt.Sprintf("the request's deadline ended before the browser was started (%s into the launch)", before.Round(time.Millisecond))
	if started {
		msg = fmt.Sprintf("the request's deadline ended %s after the browser process was started, %s into the launch, before the browser had answered",
			waited.Round(time.Millisecond), (before + waited).Round(time.Millisecond))
	}
	return action.Wrap(cause, browser.CodeLaunchTimeout, msg,
		"The request had too little time left when the browser was started. Retry with a longer deadline.")
}

// handshake waits for the browser's first answer. before is how long the launch had run when
// the browser process was started.
func (b *Browser) handshake(ctx context.Context, before time.Duration) error {
	timeout := cmpDuration(b.opts.StartTimeout, DefaultStartTimeout)
	waitFrom := time.Now()
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		v   *cdpbrowser.GetVersionResult
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := cdproto.Call(hctx, b.conn.Browser(), cdpbrowser.GetVersion, cdproto.Empty{})
		ch <- result{&v, err}
	}()
	var r result
	select {
	case r = <-ch:
	case <-b.p.done:
		return b.startFailure(nil)
	}
	if r.err == nil {
		b.version = Version{
			Product: r.v.Product, Protocol: r.v.ProtocolVersion, Revision: r.v.Revision,
			UserAgent: r.v.UserAgent, JSVersion: r.v.JsVersion,
		}
		return nil
	}
	if errors.Is(r.err, cdp.ErrDisconnected) {
		// The pipe closed: the browser is exiting. Give it a moment so its
		// exit status and last words can be reported.
		select {
		case <-b.p.done:
		case <-time.After(2 * time.Second):
		}
		return b.startFailure(r.err)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("browser launch cancelled: %w", ctx.Err())
	}
	// The caller's own deadline, ending before the time the browser is allowed for its first
	// answer, says nothing about the browser.
	if waited := time.Since(waitFrom); ctx.Err() != nil && waited < timeout {
		return launchEnded(ctx.Err(), before, waited, true)
	}
	if errors.Is(r.err, context.DeadlineExceeded) || action.CodeOf(r.err) == cdp.CodeTimeout {
		tail := b.p.stderr.lastLine()
		msg := fmt.Sprintf("the browser did not answer on the debugging pipe within %s", timeout)
		if tail != "" {
			msg += "; its last output: " + tail
		}
		if d := b.p.startDiagnosis(); d != "" {
			msg += "; " + d
		}
		return action.Wrap(errors.Join(r.err, b.stderrErr()), browser.CodeLaunchTimeout, msg,
			"The browser may be hung, or the path is not a Chromium-family browser that supports --remote-debugging-pipe. Retry, or set REYA_BROWSER_CHROME_PATH to Google Chrome.")
	}
	return action.Wrap(r.err, browser.CodeLaunchFailed, "the browser start-up handshake failed: "+r.err.Error(),
		"Retry; if it keeps failing, check the browser's output in the daemon log.")
}

// startFailure classifies a browser that exited (or closed its pipe) during
// start-up.
func (b *Browser) startFailure(cause error) error {
	b.p.waitStderr(500 * time.Millisecond)
	exit, exited := b.p.exitInfo()
	tail := string(b.p.stderr.bytes())
	err := classifyStartFailure(tail, exit, exited)
	if ae, ok := err.(*action.Error); ok {
		ae.Err = errors.Join(cause, b.stderrErr())
	}
	return err
}

func (b *Browser) stderrErr() error {
	t := strings.TrimSpace(string(b.p.stderr.bytes()))
	if t == "" {
		return nil
	}
	return fmt.Errorf("browser output (tail): %s", t)
}

// Conn returns the CDP connection.
func (b *Browser) Conn() *cdp.Conn { return b.conn }

// PID returns the browser's main process id. It is also its process group id.
func (b *Browser) PID() int { return b.p.pid }

// Path returns the executable that was started.
func (b *Browser) Path() string { return b.opts.Path }

// Engine returns the engine name.
func (b *Browser) Engine() string { return b.opts.Engine }

// Headless reports whether the browser runs headless.
func (b *Browser) Headless() bool { return b.opts.Headless }

// UserDataDir returns the profile directory.
func (b *Browser) UserDataDir() string { return b.udd }

// Ephemeral reports whether the profile directory was created by this launch.
func (b *Browser) Ephemeral() bool { return b.ephemeral }

// RemovesUserDataDir reports whether Close removes the profile directory.
func (b *Browser) RemovesUserDataDir() bool { return b.removeUDD }

// Args returns the command line after the executable.
func (b *Browser) Args() []string { return slices.Clone(b.args) }

// Warnings returns notes from building the command line (root sandbox, small
// /dev/shm, unsafe extra switches).
func (b *Browser) Warnings() []string { return slices.Clone(b.warnings) }

// Version returns the browser's Browser.getVersion answer.
func (b *Browser) Version() Version { return b.version }

// StartedAt returns when the process was started.
func (b *Browser) StartedAt() time.Time { return b.startedAt }

// Transport returns TransportPipe.
func (b *Browser) Transport() string { return TransportPipe }

// Options returns the options the browser was launched with, with the
// profile directory filled in, for a relaunch into the same profile.
func (b *Browser) Options() Options {
	o := b.opts
	o.UserDataDir = b.udd
	o.RemoveUserDataDir = b.removeUDD
	o.ExtraArgs = slices.Clone(o.ExtraArgs)
	o.EngineArgs = slices.Clone(o.EngineArgs)
	o.Env = slices.Clone(o.Env)
	o.UnsetEnv = slices.Clone(o.UnsetEnv)
	o.ManagedRoots = slices.Clone(o.ManagedRoots)
	return o
}

// Done is closed once the browser's main process has exited and been reaped.
func (b *Browser) Done() <-chan struct{} { return b.p.done }

// Exit returns how the main process ended; ok is false while it runs.
func (b *Browser) Exit() (e Exit, ok bool) { return b.p.exitInfo() }

// StderrTail returns the last StderrTailBytes of the browser's output.
func (b *Browser) StderrTail() string { return string(b.p.stderr.bytes()) }

// CloseRequested reports whether Close has been called.
func (b *Browser) CloseRequested() bool { return b.closing.Load() }

func prepareUserDataDir(o Options) (dir string, remove, ephemeral bool, err error) {
	for _, r := range o.ManagedRoots {
		if err := CheckManagedRoot(r); err != nil {
			return "", false, false, err
		}
	}
	if o.EphemeralRoot != "" {
		if err := CheckManagedRoot(o.EphemeralRoot); err != nil {
			return "", false, false, err
		}
	}
	if o.UserDataDir == "" {
		root := o.EphemeralRoot
		if root == "" || !filepath.IsAbs(root) {
			return "", false, false, action.New(browser.CodeArgInvalid,
				fmt.Sprintf("an ephemeral profile needs an absolute root directory, got %q", root),
				"Set the daemon's data directory (config) so ephemeral profiles have a home.")
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", false, false, action.Wrap(err, browser.CodeLaunchFailed,
				"could not create the ephemeral profile root "+root, "Check the permissions of the data directory.")
		}
		d, err := os.MkdirTemp(root, "udd-"+safeName(o.Session)+"-")
		if err != nil {
			return "", false, false, action.Wrap(err, browser.CodeLaunchFailed,
				"could not create an ephemeral profile in "+root, "Check the permissions of the data directory.")
		}
		return d, true, true, nil
	}
	if !filepath.IsAbs(o.UserDataDir) {
		return "", false, false, action.New(browser.CodeArgInvalid,
			fmt.Sprintf("user-data-dir %q must be an absolute path", o.UserDataDir), "")
	}
	dir = filepath.Clean(o.UserDataDir)
	if err := checkNotDefaultDir(dir); err != nil {
		return "", false, false, err
	}
	if o.RemoveUserDataDir && !insideAny(runtime.GOOS, dir, removalRoots(o)) {
		return "", false, false, action.New(browser.CodeArgInvalid,
			"refusing to remove the profile "+dir+" when the browser closes: it is not inside the ephemeral or a managed profile directory",
			"Only profiles under the daemon's own directories can be removed. Launch without remove_user_data_dir, or use a profile under a managed directory.")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, false, action.Wrap(err, browser.CodeLaunchFailed,
			"could not create the profile directory "+dir, "Check the permissions of the profile directory.")
	}
	return dir, o.RemoveUserDataDir, false, nil
}

// removalRoots are the directories a profile must lie strictly inside to be
// removed or swept.
func removalRoots(o Options) []string {
	roots := slices.Clone(o.ManagedRoots)
	if o.EphemeralRoot != "" {
		roots = append(roots, o.EphemeralRoot)
	}
	return roots
}

var unsafeNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(s string) string {
	s = unsafeNameChars.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		return "s"
	}
	return s
}

// checkDisplay refuses a headful launch on Linux without a display. Starting
// a virtual display for it is not implemented yet.
func checkDisplay(goos string, headless bool, env []string) error {
	if goos != "linux" || headless {
		return nil
	}
	if envValue(env, "DISPLAY") != "" || envValue(env, "WAYLAND_DISPLAY") != "" {
		return nil
	}
	return action.New(browser.CodeDisplayUnavailable,
		"a headful browser needs a display, and neither DISPLAY nor WAYLAND_DISPLAY is set",
		"Launch with headless:true, or run under a display (with display.mode auto or virtual, Reya Browser starts Xvfb for headed sessions).")
}

// envValue returns the last value of key in env (exec uses the last one).
func envValue(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

func cmpDuration(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
