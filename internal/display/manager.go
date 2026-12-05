package display

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Defaults for Options.
const (
	DefaultStartTimeout = 15 * time.Second
	DefaultStopGrace    = 3 * time.Second
)

// Options configures a Manager.
type Options struct {
	// Mode is ModeAuto (empty), ModeNative, ModeVirtual or ModeOff.
	Mode string
	// Share lets sessions share a virtual display (see the package documentation).
	Share bool
	// Size is the size of every virtual display. Zero gives each display the screen size of the
	// session that needs it (its persona's), else DefaultSize.
	Size Size
	// Depth is the colour depth; zero means DefaultDepth.
	Depth int
	// Dir holds a private directory per virtual display. It is created with mode 0700.
	// Required. Use Dir(runDir).
	Dir string
	// Xvfb is the Xvfb executable; empty looks it up in PATH.
	Xvfb string
	// Bus receives display.started, display.stopped and display.failed. Nil drops them.
	Bus events.Bus
	// StartTimeout bounds a server's start-up; zero means DefaultStartTimeout.
	StartTimeout time.Duration
	// StopGrace is how long a server has to end after SIGTERM; zero means DefaultStopGrace.
	StopGrace time.Duration
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger

	// Test seams.
	probe    probeEnv
	x11Dir   string   // where servers put their sockets
	lockDir  string   // where servers put their lock files
	extraEnv []string // added to the server's environment
}

// Dir is the directory of virtual displays under a run directory.
func Dir(runDir string) string { return filepath.Join(runDir, "display") }

// Request asks for the display of one browser launch.
type Request struct {
	// Session is the session id, for events and status.
	Session string
	// Headless launches need no display.
	Headless bool
	// Screen is the screen the session's persona shows; zero when it has none.
	Screen Size
}

// Manager hands out displays to browser launches.
type Manager struct {
	o   Options
	log *slog.Logger

	mu       sync.Mutex
	shared   map[string]*instance     // live shared displays by key
	starting map[string]chan struct{} // shared displays being started, by key; closed when done
	all      map[*instance]bool       // every live display
	closed   bool
}

// New makes a Manager and reaps virtual displays a previous process left behind (see Reap).
func New(o Options) (*Manager, error) {
	if o.Dir == "" {
		return nil, errors.New("display: a directory is required")
	}
	o.Mode = strings.ToLower(strings.TrimSpace(o.Mode))
	if o.Mode == "" {
		o.Mode = ModeAuto
	}
	switch o.Mode {
	case ModeAuto, ModeNative, ModeVirtual, ModeOff:
	default:
		return nil, fmt.Errorf("display: unknown mode %q", o.Mode)
	}
	if o.Depth == 0 {
		o.Depth = DefaultDepth
	}
	if o.Size != (Size{}) && !o.Size.Valid() {
		return nil, fmt.Errorf("display: size %s is outside %dx%d to %dx%d", o.Size, MinWidth, MinHeight, MaxWidth, MaxHeight)
	}
	if o.StartTimeout <= 0 {
		o.StartTimeout = DefaultStartTimeout
	}
	if o.StopGrace <= 0 {
		o.StopGrace = DefaultStopGrace
	}
	if o.x11Dir == "" {
		o.x11Dir = DefaultX11Dir
	}
	if o.lockDir == "" {
		o.lockDir = "/tmp"
	}
	o.probe = o.probe.withDefaults()
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{o: o, log: log, shared: map[string]*instance{}, starting: map[string]chan struct{}{}, all: map[*instance]bool{}}
	if m.o.probe.goos == "windows" && o.Mode == ModeVirtual {
		// Virtual displays are an X server (Xvfb); Windows has none and needs none: headed
		// browsers open on the user's desktop, headless ones need no display.
		log.Warn("display.mode virtual has no effect on Windows: headed sessions use the desktop")
	}
	if m.o.probe.goos == "linux" {
		// Nothing is made unless the directory is there already or a display is started.
		if _, err := os.Stat(o.Dir); err == nil {
			if n, err := reap(o.Dir, o.lockDir, o.x11Dir, o.StopGrace, log); err != nil {
				log.Warn("reaping virtual displays left by an earlier run failed", "err", err)
			} else if n > 0 {
				log.Info("ended virtual displays left by an earlier run", "count", n)
			}
		}
	}
	return m, nil
}

// Mode returns the mode in effect.
func (m *Manager) Mode() string { return m.o.Mode }

// Native finds the native display (see Detect).
func (m *Manager) Native() Native { return detect(m.o.probe) }

// Windowed reports whether a session that does not say whether it wants a window should get one
// (browser.headless = auto): when there is a native display, or display.mode is virtual on Linux.
func (m *Manager) Windowed() bool {
	if m.o.probe.goos == "linux" && m.o.Mode == ModeVirtual {
		return true
	}
	return m.Native().Found()
}

// XvfbPath finds the Xvfb executable: Options.Xvfb, else Xvfb in PATH.
func (m *Manager) XvfbPath() (string, error) { return findXvfb(m.o.Xvfb) }

func findXvfb(configured string) (string, error) {
	p := configured
	if p == "" {
		var err error
		if p, err = exec.LookPath("Xvfb"); err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if fi.IsDir() || fi.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable", abs)
	}
	return abs, nil
}

// Acquire returns the display a browser launch should use. A nil Lease (and no error) means the
// environment is used as it is: a headless launch, a native display, macOS, or display.mode off.
// Otherwise the launch runs on the Lease's virtual display until Release.
func (m *Manager) Acquire(ctx context.Context, r Request) (*Lease, error) {
	if r.Headless || m.o.probe.goos != "linux" || m.o.Mode == ModeOff {
		return nil, nil
	}
	if m.o.Mode != ModeVirtual {
		n := m.Native()
		if n.Found() {
			return nil, nil
		}
		if m.o.Mode == ModeNative {
			return nil, action.New(browser.CodeDisplayUnavailable,
				"a headed browser needs a display, and there is "+n.String(),
				"Start the session headless (headless: true), run the service where a display is, or set display.mode to auto to use a virtual display (Xvfb).")
		}
	}
	exe, err := m.XvfbPath()
	if err != nil {
		if m.o.Xvfb != "" {
			return nil, action.Wrap(err, CodeXvfbNotFound, "the configured Xvfb cannot be used: "+err.Error(),
				"Fix the Xvfb path, or start the session headless (headless: true).")
		}
		return nil, xvfbMissing()
	}
	size := m.o.Size
	if size == (Size{}) {
		size = DefaultSize
		if r.Screen.Valid() {
			size = r.Screen
		}
	}
	key := ""
	if m.o.Share {
		key = fmt.Sprintf("%dx%dx%d", size.Width, size.Height, m.o.Depth)
	}
	in, err := m.instanceFor(ctx, exe, size, key, r.Session)
	if err != nil {
		m.publish("", EventFailed, map[string]any{"error": errMessage(err), "code": action.CodeOf(err), "size": size.String(),
			"depth": m.o.Depth, "phase": "start", "sessions": []string{r.Session}})
		if r.Session != "" {
			m.publish(r.Session, EventFailed, map[string]any{"error": errMessage(err), "code": action.CodeOf(err), "phase": "start"})
		}
		return nil, err
	}
	l := &Lease{m: m, in: in, session: r.Session}
	// A screen outside the limits a display can have differs from the display too.
	l.mismatch = r.Screen != (Size{}) && r.Screen != in.size
	return l, nil
}

// instanceFor returns a live display for the key with a reference for session taken, starting
// one when needed. One shared display of a key is started at a time; starts of other keys, and
// waits for them, do not hold each other up, and a waiting caller gives up with its context.
func (m *Manager) instanceFor(ctx context.Context, exe string, size Size, key, session string) (*instance, error) {
	if key != "" {
		for {
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return nil, errClosed()
			}
			if in := m.takeLocked(key, session); in != nil {
				m.mu.Unlock()
				m.saveRecord(in)
				return in, nil
			}
			wait, busy := m.starting[key]
			if !busy {
				done := make(chan struct{})
				m.starting[key] = done
				m.mu.Unlock()
				// Runs after the display is registered, so a waiter finds it.
				defer func() {
					m.mu.Lock()
					delete(m.starting, key)
					m.mu.Unlock()
					close(done)
				}()
				break
			}
			m.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return nil, startAborted(ctx)
			}
		}
	} else if err := m.checkOpen(); err != nil {
		return nil, err
	}
	in, err := m.startInstance(ctx, exe, size, m.o.Depth, key)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		in.stop()
		in.cleanup()
		return nil, errClosed()
	}
	in.mu.Lock()
	if in.exited {
		// It ended between its start and now: still a failed start, reported by the caller.
		in.mu.Unlock()
		m.mu.Unlock()
		in.cleanup()
		return nil, startFailed("it exited right after it was ready", in.exitErr())
	}
	in.ready = true
	in.refs++
	in.sessions[session]++
	in.mu.Unlock()
	m.all[in] = true
	if key != "" {
		m.shared[key] = in
	}
	m.mu.Unlock()
	m.saveRecord(in)
	m.log.Info("virtual display started", "display", in.name, "pid", in.pid, "size", size.String(), "depth", in.depth, "shared", key != "")
	m.publish("", EventStarted, in.eventData())
	return in, nil
}

// takeLocked adds a reference to the live shared display of key. m.mu is held.
func (m *Manager) takeLocked(key, session string) *instance {
	in := m.shared[key]
	if in == nil {
		return nil
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.dead || in.stopping {
		return nil
	}
	in.refs++
	in.sessions[session]++
	return in
}

func (m *Manager) checkOpen() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errClosed()
	}
	return nil
}

func errClosed() error {
	return action.New(CodeStartFailed, "the service is shutting down; no virtual display is started", "Retry once the service runs again.")
}

// release drops one reference of session; the last one stops the display.
func (m *Manager) release(in *instance, session string) {
	m.mu.Lock()
	in.mu.Lock()
	in.refs--
	if in.sessions[session]--; in.sessions[session] <= 0 {
		delete(in.sessions, session)
	}
	last := in.refs <= 0
	dead := in.dead
	stop := last && !dead && !in.stopping // Close may be stopping it already
	if stop {
		in.stopping = true
	}
	in.mu.Unlock()
	if last {
		if m.shared[in.key] == in {
			delete(m.shared, in.key)
		}
		delete(m.all, in)
	}
	m.mu.Unlock()
	switch {
	case stop:
		m.stopInstance(in, "unused")
	case !last && !dead:
		m.saveRecord(in)
	}
}

// stopInstance ends a display and removes what it left.
func (m *Manager) stopInstance(in *instance, reason string) {
	gone := in.stop()
	in.markStopped(reason)
	in.cleanup()
	if !gone {
		m.log.Warn("the virtual display could not be confirmed gone", "display", in.name, "pid", in.pid)
	}
	m.log.Info("virtual display stopped", "display", in.name, "pid", in.pid, "reason", reason)
	d := in.eventData()
	d["reason"] = reason
	m.publish("", EventStopped, d)
}

// markStopped records that a display was stopped, so its leases report it gone.
func (in *instance) markStopped(reason string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.dead {
		return
	}
	in.dead = true
	why := ""
	if reason != "" {
		why = " (" + reason + ")"
	}
	in.err = action.New(CodeLost, fmt.Sprintf("the virtual display %s the browser ran on was stopped%s", in.name, why),
		"Close this session and start it again: a new virtual display is started for it.")
}

// exited is called once a server has been reaped. A server nobody asked to stop has crashed. One
// that ends before its start completed is reported by the start, as a failed start.
func (m *Manager) exited(in *instance) {
	in.mu.Lock()
	if !in.ready {
		in.mu.Unlock()
		return
	}
	if in.stopping {
		in.mu.Unlock()
		in.markStopped("")
		return
	}
	in.dead = true
	in.err = action.New(CodeLost, fmt.Sprintf("the virtual display %s the browser ran on ended unexpectedly (%v)", in.name, in.exitErr()),
		"Close this session and start it again: a new virtual display is started for it.")
	sessions := sortedSessions(in.sessions)
	err := in.err
	in.mu.Unlock()

	m.mu.Lock()
	if m.shared[in.key] == in {
		delete(m.shared, in.key)
	}
	delete(m.all, in)
	m.mu.Unlock()

	tailText := in.stderr.String()
	m.log.Warn("virtual display ended unexpectedly", "display", in.name, "pid", in.pid, "sessions", sessions, "output", lastLines(tailText, 5))
	d := in.eventData()
	d["error"], d["code"], d["sessions"] = errMessage(err), string(CodeLost), sessions
	if tailText != "" {
		d["output_tail"] = lastLines(tailText, 10)
	}
	m.publish("", EventFailed, d)
	for _, s := range sessions {
		if s != "" {
			m.publish(s, EventFailed, map[string]any{"display": in.name, "pid": in.pid, "error": errMessage(err), "code": string(CodeLost)})
		}
	}
	// The events go first, so they come before what the sessions' supervisors report.
	close(in.lost)
	in.cleanup()
}

// Close stops every display, in use or not. Acquire fails afterwards.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	all := make([]*instance, 0, len(m.all))
	for in := range m.all {
		in.mu.Lock()
		in.stopping = true
		in.mu.Unlock()
		all = append(all, in)
	}
	m.all, m.shared = map[*instance]bool{}, map[string]*instance{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, in := range all {
		wg.Go(func() { m.stopInstance(in, "shutdown") })
	}
	wg.Wait()
}

// Status lists the live virtual displays.
func (m *Manager) Status() []Status {
	m.mu.Lock()
	all := make([]*instance, 0, len(m.all))
	for in := range m.all {
		all = append(all, in)
	}
	m.mu.Unlock()
	out := make([]Status, 0, len(all))
	for _, in := range all {
		out = append(out, in.status())
	}
	sortStatus(out)
	return out
}

func (m *Manager) publish(session, typ string, data map[string]any) {
	if m.o.Bus == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	m.o.Bus.Publish(events.Event{Session: session, Type: typ, Data: raw})
}

func (in *instance) eventData() map[string]any {
	return map[string]any{"display": in.name, "pid": in.pid, "size": in.size.String(), "depth": in.depth, "shared": in.key != ""}
}

func (in *instance) status() Status {
	in.mu.Lock()
	defer in.mu.Unlock()
	return Status{Display: in.name, PID: in.pid, Size: in.size.String(), Depth: in.depth, Shared: in.key != "",
		Sessions: sortedSessions(in.sessions), StartedAt: in.started}
}

func sortedSessions(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Lease is one launch's use of a virtual display. It implements the supervisor's dependency
// check: Lost and Err.
type Lease struct {
	m        *Manager
	in       *instance
	session  string
	mismatch bool
	released atomic.Bool
}

// Display returns the display name, ":N".
func (l *Lease) Display() string { return l.in.name }

// Size returns the display's size.
func (l *Lease) Size() Size { return l.in.size }

// Depth returns the display's colour depth.
func (l *Lease) Depth() int { return l.in.depth }

// Shared reports whether other sessions may use the display too.
func (l *Lease) Shared() bool { return l.in.key != "" }

// Mismatch reports whether the display's size differs from the screen the request named.
func (l *Lease) Mismatch() bool { return l.mismatch }

// PID returns the server's process id.
func (l *Lease) PID() int { return l.in.pid }

// Env returns the environment entries the browser needs for the display.
func (l *Lease) Env() []string {
	return []string{"DISPLAY=" + l.in.name, "XAUTHORITY=" + l.in.auth, "XDG_SESSION_TYPE=x11"}
}

// UnsetEnv names the variables to take out of the browser's inherited environment, so it uses
// the X display and nothing else: the Wayland ones, toolkit backend choices, and the display
// variables Env sets.
func (l *Lease) UnsetEnv() []string {
	return []string{"WAYLAND_DISPLAY", "WAYLAND_SOCKET", "DISPLAY", "XAUTHORITY", "XDG_SESSION_TYPE",
		// Toolkit and library backend choices that could point at Wayland or another backend.
		"GDK_BACKEND", "QT_QPA_PLATFORM", "MOZ_ENABLE_WAYLAND", "CLUTTER_BACKEND", "SDL_VIDEODRIVER", "ELECTRON_OZONE_PLATFORM_HINT"}
}

// Args returns the browser switches for the display: the X11 platform, so Chrome never tries
// Wayland.
func (l *Lease) Args() []string { return []string{"--ozone-platform=x11"} }

// Lost is closed when the display ends without being asked to.
func (l *Lease) Lost() <-chan struct{} { return l.in.lost }

// Err reports why the display is gone (DISPLAY_LOST: it crashed, or was stopped), or nil while it
// works. It checks the
// server at once, so a browser that exited because its display went away is told so even before
// the server has been reaped.
func (l *Lease) Err() error {
	in := l.in
	if err := in.deadErr(); err != nil {
		return err
	}
	if in.check(time.Second) == nil {
		return nil
	}
	// It does not answer: give its exit a moment to be noticed.
	select {
	case <-in.lost:
	case <-in.settled:
	case <-time.After(2 * time.Second):
	}
	return in.deadErr()
}

func (in *instance) deadErr() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.dead {
		return in.err
	}
	return nil
}

// Release gives the display back; the last user stops it. Release more than once does nothing.
func (l *Lease) Release() {
	if l == nil || !l.released.CompareAndSwap(false, true) {
		return
	}
	l.m.release(l.in, l.session)
}

func errMessage(err error) string {
	var ae *action.Error
	if errors.As(err, &ae) {
		return ae.Message
	}
	return err.Error()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func sortStatus(s []Status) {
	slices.SortFunc(s, func(a, b Status) int { return strings.Compare(a.Display, b.Display) })
}
