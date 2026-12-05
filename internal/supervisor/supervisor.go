// Package supervisor runs one browser for one session and keeps it alive.
//
// Start launches the browser (package launcher), attaches to its targets
// (package targets) with isolated worlds (package worlds), writes a run
// record, and watches it:
//
//   - The main process exiting is noticed at once. An exit we did not ask for
//     is classified: a headful browser exiting cleanly was closed by its user
//     (no restart); an engine-specific exit (a license refusal) is final;
//     anything else is a crash.
//   - A health ping (Browser.getVersion) runs on an interval; several misses
//     in a row mark the browser unresponsive, and it is killed and treated as
//     crashed.
//   - With the on-crash restart policy, a crashed browser is relaunched into
//     the same profile after a backoff (1 s, 2 s, 4 s), at most three times in
//     five minutes; after that the session stays crashed. With restore_tabs,
//     the last known pages are reopened in the background.
//
// Everything notable is published on the event bus: browser.launched,
// browser.exited, browser.crashed, browser.unresponsive, browser.restarted,
// the target.* events and the connection's cdp.* notices.
//
// SweepOrphans, run once when the daemon starts, ends browsers that a
// previous daemon left behind.
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// RestartPolicy says what happens after a crash.
type RestartPolicy string

// Restart policies.
const (
	// RestartNever leaves the session crashed (the default for ephemeral
	// profiles).
	RestartNever RestartPolicy = "never"
	// RestartOnCrash relaunches into the same profile (the default for
	// persistent profiles).
	RestartOnCrash RestartPolicy = "on-crash"
)

// State is the supervisor's state.
type State string

// States.
const (
	StateRunning    State = "running"
	StateRestarting State = "restarting"
	// StateCrashed is final: the browser crashed and will not be restarted.
	StateCrashed State = "crashed"
	// StateExited is final: the browser ended on its own without crashing
	// (closed by its user).
	StateExited State = "exited"
	// StateClosed is final: Close was called.
	StateClosed State = "closed"
)

// Event types published on the bus.
const (
	EventLaunched     = "browser.launched"
	EventExited       = "browser.exited"
	EventCrashed      = "browser.crashed"
	EventUnresponsive = "browser.unresponsive"
	EventRestarted    = "browser.restarted"
)

// Reasons in browser.exited events.
const (
	ReasonClosed       = "closed"
	ReasonUserClosed   = "user_closed"
	ReasonOrphanReaped = "orphan_reaped"
)

// Bounds of background work.
const (
	// connLostGrace is how long a browser whose pipe closed may take to exit.
	connLostGrace = 2 * time.Second
	// restoreParallel and restoreTimeout bound tab restore after a restart.
	restoreParallel = 4
	restoreTimeout  = 15 * time.Second
)

// Defaults for Options.
const (
	DefaultHealthInterval = 15 * time.Second
	DefaultHealthTimeout  = 5 * time.Second
	DefaultHealthMisses   = 3
	DefaultMaxRestarts    = 3
	DefaultRestartWindow  = 5 * time.Minute
)

// DefaultBackoff waits 1 s before the first restart in the window, then 2 s,
// then 4 s.
func DefaultBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return time.Second << min(attempt-1, 6)
}

// Options configures a Supervisor.
type Options struct {
	// Session is the session id, used for events, run records and the
	// ephemeral profile's name. Required.
	Session string
	// Launch describes the browser. Its CDP options are shared by every
	// launch: one Policy (created in ModeStandard when nil) and one AuditLog
	// span restarts.
	Launch launcher.Options
	// Restart is the restart policy. Empty means RestartNever.
	Restart RestartPolicy
	// RestoreTabs reopens the last known pages after a restart.
	RestoreTabs bool
	// Bus receives the events. Nil drops them.
	Bus events.Bus
	// RunDir is the daemon's run directory; run records go under
	// RunDir/browsers. Empty disables run records.
	RunDir string

	// WorldName is the isolated-world name; empty means a random one. It is
	// kept across restarts.
	WorldName string
	// Hooks are added to the target init pipeline of every launch.
	Hooks []targets.Hook
	// InitTimeout bounds each target's init pipeline (targets default if 0).
	InitTimeout time.Duration
	// Setup runs after each launch, before targets are attached. An error
	// fails that launch.
	Setup func(ctx context.Context, inst *Instance) error

	// HealthInterval, HealthTimeout and HealthMisses tune the health ping.
	// A negative HealthInterval turns it off.
	HealthInterval time.Duration
	HealthTimeout  time.Duration
	HealthMisses   int
	// MaxRestarts within RestartWindow; Backoff gives the wait before the
	// n-th restart in the window (1-based).
	MaxRestarts   int
	RestartWindow time.Duration
	Backoff       func(attempt int) time.Duration
	// Now is the clock for the restart window (tests).
	Now func() time.Time

	// ClassifyExit lets an engine recognize its own exits (for example
	// license refusals). A non-nil error is final: no restart, and calls get
	// that error.
	ClassifyExit func(exit launcher.Exit, stderrTail string) error

	// Requires is something outside the browser that it cannot run without
	// (its virtual display). When it is lost, the browser is ended and not
	// restarted, and calls get its error. A browser that exits or stops
	// answering is checked against it first.
	Requires Dependency

	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Dependency is what Options.Requires names.
type Dependency interface {
	// Lost is closed once the dependency is gone for good.
	Lost() <-chan struct{}
	// Err says why it is gone, or is nil while it works. It may take a
	// moment to answer.
	Err() error
}

// ReasonDependency is the reason in the browser.crashed event of a browser
// ended because Options.Requires was lost.
const ReasonDependency = "dependency_lost"

// Instance is one launch of the browser with its target registry and
// isolated worlds.
type Instance struct {
	Browser *launcher.Browser
	Targets *targets.Manager
	Worlds  *worlds.Registry
	// Attempt is 0 for the first launch and n for the n-th restart.
	Attempt int
}

// Info describes the supervised browser.
type Info struct {
	State       State     `json:"state"`
	PID         int       `json:"pid,omitempty"`
	Engine      string    `json:"engine"`
	Version     string    `json:"version,omitempty"`
	Binary      string    `json:"binary"`
	Headless    bool      `json:"headless"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	Restarts    int       `json:"restarts"`
	Transport   string    `json:"transport"`
	UserDataDir string    `json:"user_data_dir,omitempty"`
}

// Supervisor owns one session's browser.
type Supervisor struct {
	o      Options
	log    *slog.Logger
	policy *cdp.Policy
	audit  *cdp.AuditLog
	world  string

	stop        chan struct{}
	monitorDone chan struct{}
	// life ends when Close starts; background work (tab restore) uses it.
	life       context.Context
	lifeCancel context.CancelFunc
	bg         sync.WaitGroup

	mu        sync.Mutex
	state     State
	inst      *Instance
	err       error
	restarts  []time.Time
	total     int
	changed   chan struct{}
	closing   bool
	closedRep *launcher.CloseReport
	closedErr error
	// last is the most recent browser, kept after it ended so that Close
	// can report on it; exitedSent records that its browser.exited event
	// was published.
	last       *launcher.Browser
	exitedSent bool

	// adopt is the started browser the first launch takes (Adopt); nil
	// otherwise and after it.
	adopt *Prelaunched
}

// Start launches the browser and starts supervising it. A failed first
// launch is returned as is (no restart).
func Start(ctx context.Context, o Options) (*Supervisor, error) {
	return startWith(ctx, o, nil)
}

// startWith is Start, or Adopt when pre is set: the first launch then takes pre's
// browser instead of starting one.
func startWith(ctx context.Context, o Options, pre *Prelaunched) (*Supervisor, error) {
	if o.Session == "" {
		return nil, errors.New("supervisor: a session id is required")
	}
	if o.Restart == "" {
		o.Restart = RestartNever
	}
	if o.Restart != RestartNever && o.Restart != RestartOnCrash {
		return nil, action.New(browser.CodeArgInvalid, fmt.Sprintf("unknown restart policy %q", o.Restart),
			`Use "never" or "on-crash".`)
	}
	if o.HealthInterval == 0 {
		o.HealthInterval = DefaultHealthInterval
	}
	if o.HealthTimeout <= 0 {
		o.HealthTimeout = DefaultHealthTimeout
	}
	if o.HealthMisses <= 0 {
		o.HealthMisses = DefaultHealthMisses
	}
	if o.MaxRestarts <= 0 {
		o.MaxRestarts = DefaultMaxRestarts
	}
	if o.RestartWindow <= 0 {
		o.RestartWindow = DefaultRestartWindow
	}
	if o.Backoff == nil {
		o.Backoff = DefaultBackoff
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Launch.Session == "" {
		o.Launch.Session = o.Session
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	world := o.WorldName
	if world == "" {
		world = worlds.RandomName()
	}
	s := &Supervisor{
		o: o, log: log.With("session", o.Session), world: world,
		policy: o.Launch.CDP.Policy, audit: o.Launch.CDP.Audit,
		stop: make(chan struct{}), monitorDone: make(chan struct{}), changed: make(chan struct{}),
	}
	s.life, s.lifeCancel = context.WithCancel(context.Background())
	if s.policy == nil {
		s.policy = cdp.NewPolicy(cdp.ModeStandard)
	}
	if s.audit == nil {
		s.audit = cdp.NewAuditLog(0)
	}
	s.adopt = pre
	inst, err := s.launch(ctx, o.Launch, 0)
	if err != nil {
		return nil, err
	}
	s.inst, s.state = inst, StateRunning
	go s.monitor()
	return s, nil
}

// launch starts one instance and wires it up.
func (s *Supervisor) launch(ctx context.Context, lo launcher.Options, attempt int) (_ *Instance, err error) {
	// lo may come from a previous launch's Options(), which already carries
	// the wrapper below: always wrap the caller's own callback.
	userNotice := s.o.Launch.CDP.OnNotice
	lo.CDP.Policy, lo.CDP.Audit = s.policy, s.audit
	lo.CDP.OnNotice = func(n cdp.Notice) {
		data := map[string]any{}
		for k, v := range n.Data {
			data[k] = v
		}
		if n.SessionID != "" {
			data["cdp_session"] = n.SessionID
		}
		s.publish(n.Type, data)
		if userNotice != nil {
			userNotice(n)
		}
	}
	if lo.Logger == nil {
		lo.Logger = s.log
	}
	var b *launcher.Browser
	if pre := s.adopt; pre != nil {
		// The first launch of an adopted browser: it already runs, and its connection's notices
		// reach this supervisor from now on.
		s.adopt = nil
		pre.notices(lo.CDP.OnNotice)
		b = pre.b
	} else if b, err = launcher.Launch(ctx, lo); err != nil {
		return nil, err
	}
	inst := &Instance{Browser: b, Attempt: attempt}
	defer func() {
		if err != nil {
			s.discard(inst, true)
		}
	}()
	if inst.Worlds, err = worlds.New(b.Conn(), s.world, worlds.Options{Logger: s.log}); err != nil {
		return nil, err
	}
	reg := inst.Worlds
	inst.Targets = targets.New(b.Conn(), targets.Options{
		InitTimeout: s.o.InitTimeout,
		Logger:      s.log,
		OnAttach: func(t *targets.Target) {
			if t.Type() == "page" || t.Type() == "iframe" {
				reg.Track(t.Session())
			}
		},
		Emit: func(e targets.Event) { s.publish(e.Type, e.Data) },
	})
	for _, h := range s.o.Hooks {
		inst.Targets.AddHook(h)
	}
	if s.o.Setup != nil {
		if err = s.o.Setup(ctx, inst); err != nil {
			return nil, err
		}
	}
	if err = inst.Targets.Start(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.last, s.exitedSent = b, false
	s.mu.Unlock()
	s.writeRecord(b)
	s.publish(EventLaunched, map[string]any{
		"pid": b.PID(), "version": b.Version().Product, "engine": b.Engine(), "transport": b.Transport(), "attempt": attempt,
	})
	s.log.Info("browser launched", "pid", b.PID(), "version", b.Version().Product, "attempt", attempt)
	return inst, nil
}

// discard tears an instance down. keep keeps the profile for a relaunch.
func (s *Supervisor) discard(inst *Instance, kill bool) launcher.CloseReport {
	if inst.Targets != nil {
		inst.Targets.Close()
	}
	if inst.Worlds != nil {
		inst.Worlds.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep, _ := inst.Browser.Close(ctx, launcher.CloseOptions{Kill: kill, KeepUserDataDir: true})
	if rep.ConfirmedGone {
		s.removeRecord()
	}
	return rep
}

func (s *Supervisor) recordDir() string {
	if s.o.RunDir == "" {
		return ""
	}
	return filepath.Join(s.o.RunDir, proc.RunRecordSubdir)
}

func (s *Supervisor) writeRecord(b *launcher.Browser) {
	dir := s.recordDir()
	if dir == "" {
		return
	}
	rec := proc.RunRecord{
		Session: s.o.Session, PID: b.PID(), PGID: b.PID(), UserDataDir: b.UserDataDir(),
		Engine: b.Engine(), Exe: b.Path(), DaemonPID: os.Getpid(), StartedAt: b.StartedAt(), Owned: true,
	}
	if p, err := proc.Info(b.PID()); err == nil {
		rec.ProcStart = p.Start
	}
	if err := proc.WriteRunRecord(dir, rec); err != nil {
		s.log.Warn("could not write the run record", "err", err)
	}
}

func (s *Supervisor) removeRecord() {
	if dir := s.recordDir(); dir != "" {
		if err := proc.RemoveRunRecord(dir, s.o.Session); err != nil {
			s.log.Warn("could not remove the run record", "err", err)
		}
	}
}

func (s *Supervisor) publish(typ string, data map[string]any) {
	if s.o.Bus == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	s.o.Bus.Publish(events.Event{Session: s.o.Session, Type: typ, Data: raw})
}

func (s *Supervisor) setState(st State, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.err = st, err
	close(s.changed)
	s.changed = make(chan struct{})
}

// monitor watches the current instance until Close or a final state.
func (s *Supervisor) monitor() {
	defer close(s.monitorDone)
	for {
		s.mu.Lock()
		inst := s.inst
		s.mu.Unlock()
		unresponsive := s.watch(inst)
		select {
		case <-s.stop:
			return
		default:
		}
		if !s.afterFailure(inst, unresponsive) {
			return
		}
	}
}

// watch returns when the instance's browser exited (false) or stopped
// answering (true), or when Close was called.
func (s *Supervisor) watch(inst *Instance) (unresponsive bool) {
	var tick <-chan time.Time
	if s.o.HealthInterval > 0 {
		t := time.NewTicker(s.o.HealthInterval)
		defer t.Stop()
		tick = t.C
	}
	results := make(chan error, 1)
	pinging := false
	misses := 0
	var lost <-chan struct{}
	if s.o.Requires != nil {
		lost = s.o.Requires.Lost()
	}
	for {
		select {
		case <-s.stop:
			return false
		case <-lost:
			// afterFailure ends the browser with the dependency's error.
			return true
		case <-inst.Browser.Done():
			return false
		case <-inst.Browser.Conn().Done():
			// The pipe broke. A browser that is exiting is reaped in a
			// moment; one that keeps running without its pipe is useless.
			select {
			case <-inst.Browser.Done():
				return false
			case <-s.stop:
				return false
			case <-time.After(connLostGrace):
				s.log.Warn("the browser's debugging pipe closed but the browser keeps running")
				return true
			}
		case <-tick:
			if pinging {
				continue
			}
			pinging = true
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), s.o.HealthTimeout)
				defer cancel()
				_, err := cdproto.Call(ctx, inst.Browser.Conn().Browser(), cdpbrowser.GetVersion, cdproto.Empty{})
				results <- err
			}()
		case err := <-results:
			pinging = false
			if err == nil {
				misses = 0
				continue
			}
			misses++
			s.log.Warn("browser health check failed", "misses", misses, "err", err)
			if misses >= s.o.HealthMisses {
				return true
			}
		}
	}
}

// afterFailure handles a browser that exited or stopped answering. It
// returns true when a new instance is running and should be watched.
func (s *Supervisor) afterFailure(inst *Instance, unresponsive bool) bool {
	b := inst.Browser
	if s.dependencyLost(inst, false) {
		return false
	}
	pages := pageURLs(inst.Targets)
	if unresponsive {
		s.publish(EventUnresponsive, map[string]any{"pid": b.PID(), "misses": s.o.HealthMisses})
		rep := s.discard(inst, true)
		s.log.Warn("browser unresponsive; killed it", "pid", b.PID(), "confirmed_gone", rep.ConfirmedGone)
	} else {
		s.discard(inst, false)
	}
	exit, _ := b.Exit()
	tail := b.StderrTail()

	if !unresponsive {
		if !b.Headless() && exit.Code == 0 && exit.Signal == "" {
			s.publish(EventExited, map[string]any{"reason": ReasonUserClosed, "pid": b.PID()})
			s.mu.Lock()
			s.exitedSent = true
			s.mu.Unlock()
			s.final(b, StateExited, action.New(CodeClosed, "the browser was closed by its user",
				"Close this session, or start it again to get a new browser."))
			return false
		}
		if s.o.ClassifyExit != nil {
			if err := s.o.ClassifyExit(exit, tail); err != nil {
				s.publish(EventCrashed, crashData(b, exit, tail))
				s.final(b, StateCrashed, err)
				return false
			}
		}
		s.publish(EventCrashed, crashData(b, exit, tail))
		s.log.Warn("browser crashed", "pid", b.PID(), "exit", exit.String())
	}
	cause := crashErr(unresponsive, exit)

	lo := b.Options()
	for {
		attempt, ok := s.reserveRestart()
		if !ok {
			s.final(b, StateCrashed, cause)
			return false
		}
		s.setState(StateRestarting, nil)
		t := time.NewTimer(s.o.Backoff(attempt))
		select {
		case <-s.stop:
			// Close takes over: it reports on b and removes its profile.
			t.Stop()
			return false
		case <-t.C:
		}
		if s.dependencyLost(inst, true) {
			return false
		}
		next, err := s.launch(s.life, lo, s.totalRestarts()+1)
		if err != nil {
			select {
			case <-s.stop:
				return false
			default:
			}
			s.log.Warn("browser restart failed", "attempt", attempt, "err", err)
			cause = action.Wrap(err, browser.CodeCrashed, "the browser crashed and could not be restarted: "+errMessage(err),
				"Close the session and create it again; check the daemon log if it keeps failing.")
			continue
		}
		s.mu.Lock()
		s.total++
		s.inst = next
		s.mu.Unlock()
		s.publish(EventRestarted, map[string]any{"attempt": attempt, "pid": next.Browser.PID()})
		s.setState(StateRunning, nil)
		if s.o.RestoreTabs && len(pages) > 0 {
			s.bg.Add(1)
			go func() {
				defer s.bg.Done()
				s.restoreTabs(next, pages)
			}()
		}
		return true
	}
}

// dependencyLost ends the session's browser for good when Options.Requires
// is gone, and reports whether it did. discarded says the instance was
// already discarded.
func (s *Supervisor) dependencyLost(inst *Instance, discarded bool) bool {
	if s.o.Requires == nil {
		return false
	}
	derr := s.o.Requires.Err()
	if derr == nil {
		return false
	}
	b := inst.Browser
	if !discarded {
		s.discard(inst, true)
	}
	s.publish(EventCrashed, map[string]any{"pid": b.PID(), "reason": ReasonDependency,
		"code": action.CodeOf(derr), "error": errMessage(derr)})
	s.log.Warn("the browser cannot run without what it depends on; it was ended", "pid", b.PID(), "err", derr)
	s.final(b, StateCrashed, derr)
	return true
}

// reserveRestart records a restart in the window, if one is allowed, and
// returns its 1-based number within the window.
func (s *Supervisor) reserveRestart() (int, bool) {
	if s.o.Restart != RestartOnCrash {
		return 0, false
	}
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restarts = slices.DeleteFunc(s.restarts, func(t time.Time) bool { return now.Sub(t) >= s.o.RestartWindow })
	if len(s.restarts) >= s.o.MaxRestarts || s.closing {
		return 0, false
	}
	s.restarts = append(s.restarts, now)
	return len(s.restarts), true
}

func (s *Supervisor) totalRestarts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// final enters a final state and removes an ephemeral profile.
func (s *Supervisor) final(b *launcher.Browser, st State, err error) {
	s.mu.Lock()
	s.inst = nil
	s.mu.Unlock()
	s.removeProfile(b)
	s.setState(st, err)
}

// removeProfile removes an ephemeral profile kept for a restart that will
// not happen. The launcher removes it only once the browser is confirmed
// gone, and only inside its own directories.
func (s *Supervisor) removeProfile(b *launcher.Browser) {
	if !b.RemovesUserDataDir() {
		return
	}
	if _, err := b.RemoveProfile(); err != nil {
		s.log.Warn("kept the ephemeral profile", "dir", b.UserDataDir(), "err", err)
	}
}

func crashData(b *launcher.Browser, exit launcher.Exit, tail string) map[string]any {
	d := map[string]any{"pid": b.PID(), "stderr_tail": lastLines(tail, 20, 4096)}
	if exit.Signal != "" {
		d["signal"] = exit.Signal
	} else {
		d["exit_code"] = exit.Code
	}
	return d
}

func crashErr(unresponsive bool, exit launcher.Exit) error {
	if unresponsive {
		return action.New(browser.CodeUnresponsive, "the browser stopped responding and was ended",
			"Close the session and create it again. If it keeps happening, the pages may be too heavy for this machine.")
	}
	return action.New(browser.CodeCrashed, "the browser crashed ("+exit.String()+")",
		"Close the session and create it again. Persistent profiles restart on their own unless they crash repeatedly.")
}

func errMessage(err error) string {
	var ae *action.Error
	if errors.As(err, &ae) {
		return ae.Message
	}
	return err.Error()
}

// lastLines returns the last n lines of s, at most max bytes.
func lastLines(s string, n, max int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

// pageURLs returns the URLs of the known top-level pages worth reopening.
func pageURLs(m *targets.Manager) []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, p := range m.Pages() {
		u := p.URL
		if p.Subtype != "" || u == "" || u == "about:blank" || strings.HasPrefix(u, "chrome:") ||
			strings.HasPrefix(u, "chrome-") || strings.HasPrefix(u, "devtools:") {
			continue
		}
		out = append(out, u)
	}
	return out
}

// restoreTabs reopens urls in the background, each in a tab prepared by the
// init hooks before it loads.
// restoreTabs reopens urls in the background, a few at a time, each in a
// tab prepared by the init hooks before it loads. Close cancels it.
func (s *Supervisor) restoreTabs(inst *Instance, urls []string) {
	sem := make(chan struct{}, restoreParallel)
	var wg sync.WaitGroup
	for _, u := range urls {
		select {
		case sem <- struct{}{}:
		case <-s.life.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			ctx, cancel := context.WithTimeout(s.life, restoreTimeout)
			defer cancel()
			if _, err := inst.Targets.Open(ctx, u, targets.OpenOptions{Background: true}); err != nil && s.life.Err() == nil {
				s.log.Warn("could not reopen a tab after the restart", "url", u, "err", err)
			}
		}()
	}
	wg.Wait()
}

// Instance returns the running instance. While a restart is in progress it
// waits for it (bounded by ctx). In a final state it returns why:
// BROWSER_CRASHED, BROWSER_UNRESPONSIVE, BROWSER_CLOSED or an engine error.
func (s *Supervisor) Instance(ctx context.Context) (*Instance, error) {
	for {
		s.mu.Lock()
		st, inst, err, ch := s.state, s.inst, s.err, s.changed
		s.mu.Unlock()
		switch st {
		case StateRunning:
			return inst, nil
		case StateClosed:
			return nil, action.New(CodeClosed, "the session's browser was closed", "Create the session again.")
		case StateCrashed, StateExited:
			return nil, err
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, action.Wrap(ctx.Err(), browser.CodeCrashed, "the browser is restarting after a crash",
				"Retry in a few seconds.")
		}
	}
}

// State returns the current state.
func (s *Supervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Err returns why the supervisor is in a final state, or nil.
func (s *Supervisor) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Changed returns a channel closed at the next state change.
func (s *Supervisor) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// Restarts returns how many restarts succeeded.
func (s *Supervisor) Restarts() int { return s.totalRestarts() }

// WorldName returns the isolated-world name used by every launch.
func (s *Supervisor) WorldName() string { return s.world }

// Policy returns the call policy shared by every launch.
func (s *Supervisor) Policy() *cdp.Policy { return s.policy }

// Audit returns the audit log shared by every launch.
func (s *Supervisor) Audit() *cdp.AuditLog { return s.audit }

// Info describes the browser.
func (s *Supervisor) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := Info{
		State: s.state, Engine: cmpStr(s.o.Launch.Engine, browser.EngineChrome), Binary: s.o.Launch.Path,
		Headless: s.o.Launch.Headless, Restarts: s.total, Transport: launcher.TransportPipe,
	}
	if s.inst != nil {
		b := s.inst.Browser
		i.PID, i.Version, i.StartedAt, i.UserDataDir = b.PID(), b.Version().Product, b.StartedAt(), b.UserDataDir()
	}
	return i
}

func cmpStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Close ends supervision and closes the browser (Browser.close first unless
// force). It removes an ephemeral profile and the run record once the
// browser is confirmed gone. Later calls return the first result.
func (s *Supervisor) Close(ctx context.Context, force bool) (launcher.CloseReport, error) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		<-s.monitorDone
		s.mu.Lock()
		defer s.mu.Unlock()
		for s.closedRep == nil && s.state != StateClosed {
			ch := s.changed
			s.mu.Unlock()
			<-ch
			s.mu.Lock()
		}
		if s.closedRep == nil {
			return launcher.CloseReport{}, s.closedErr
		}
		return *s.closedRep, s.closedErr
	}
	s.closing = true
	close(s.stop)
	s.mu.Unlock()
	s.lifeCancel()
	<-s.monitorDone
	s.bg.Wait()

	// The browser to report on: the running one, or the last one (which
	// ended in a crash, possibly while a restart waited for its backoff).
	s.mu.Lock()
	inst, b := s.inst, s.last
	s.inst = nil
	sent := s.exitedSent
	s.exitedSent = true
	s.mu.Unlock()
	var rep launcher.CloseReport
	var err error
	if inst != nil {
		inst.Targets.Close()
		inst.Worlds.Close()
		b = inst.Browser
	}
	if b != nil {
		// Close is idempotent: for a browser that already ended it returns
		// the report of its first close.
		rep, err = b.Close(ctx, launcher.CloseOptions{Force: force})
		if rep.ConfirmedGone {
			s.removeRecord()
			if b.RemovesUserDataDir() && !rep.RemovedUserDataDir {
				if gone, rerr := b.RemoveProfile(); rerr != nil {
					s.log.Warn("kept the ephemeral profile", "dir", b.UserDataDir(), "err", rerr)
				} else {
					rep.RemovedUserDataDir = gone
				}
			}
		}
		if !sent {
			s.publish(EventExited, map[string]any{"reason": ReasonClosed, "pid": rep.PID, "ended_by": rep.EndedBy})
		}
	}
	s.mu.Lock()
	s.closedRep, s.closedErr = &rep, err
	s.mu.Unlock()
	s.setState(StateClosed, nil)
	return rep, err
}
