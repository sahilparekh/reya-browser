//go:build unix

package display

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// fakeRig is a Manager whose Xvfb is the fake in main_test.go, with its sockets and lock files in
// a directory of the test's own.
type fakeRig struct {
	m       *Manager
	bus     *events.Broker
	dir     string // Options.Dir
	x11Dir  string
	lockDir string
}

func newRig(t *testing.T, mode string, mod func(*Options)) *fakeRig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sock := shortDir(t)
	r := &fakeRig{bus: events.New(events.Config{}), dir: filepath.Join(t.TempDir(), "display"), x11Dir: sock, lockDir: sock}
	t.Cleanup(r.bus.Close)
	o := Options{
		Mode: ModeAuto, Share: true, Dir: r.dir, Xvfb: exe, Bus: r.bus,
		StartTimeout: 10 * time.Second, StopGrace: 300 * time.Millisecond,
		probe:  probeEnv{goos: "linux", getenv: envOf(nil), x11Dir: sock},
		x11Dir: sock, lockDir: sock,
		extraEnv: []string{fakeEnv + "=1", fakeModeEnv + "=" + mode, fakeX11DirEnv + "=" + sock, fakeLockDirEnv + "=" + sock},
	}
	if mod != nil {
		mod(&o)
	}
	r.m, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.m.Close)
	return r
}

func (r *fakeRig) acquire(t *testing.T, session string, screen Size) *Lease {
	t.Helper()
	l, err := r.m.Acquire(context.Background(), Request{Session: session, Screen: screen})
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		t.Fatal("no virtual display")
	}
	return l
}

// events returns the display events published so far, of every session and the daemon.
func (r *fakeRig) events(t *testing.T) []events.Event {
	t.Helper()
	evs, _, _ := r.bus.ReadSince(events.Filter{Session: events.AllSessions, Types: []string{"display.*"}}, 0, 1000)
	return evs
}

func countType(evs []events.Event, typ, session string) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ && e.Session == session {
			n++
		}
	}
	return n
}

func alive(pid int) bool {
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still runs", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func instanceDirs(t *testing.T, dir string) []string {
	t.Helper()
	ds, _ := filepath.Glob(filepath.Join(dir, "x-*"))
	return ds
}

// Headless launches, macOS, mode off and a native display need nothing; native mode without a
// display and auto without Xvfb fail the headed start with a code and hint, never headless.
func TestAcquireDecisions(t *testing.T) {
	ctx := context.Background()
	x11 := shortDir(t)
	listenUnix(t, filepath.Join(x11, "X3"))
	mk := func(mode, goos string, env map[string]string, xvfb string) *Manager {
		m, err := New(Options{Mode: mode, Dir: filepath.Join(t.TempDir(), "d"), Xvfb: xvfb,
			probe: probeEnv{goos: goos, getenv: envOf(env), x11Dir: x11}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m
	}
	none := map[string]string{"DISPLAY": ":9"} // set, but nothing answers
	native := map[string]string{"DISPLAY": ":3"}
	for _, c := range []struct {
		name, mode, goos string
		env              map[string]string
		headless         bool
		code             action.Code
	}{
		{"headless", ModeAuto, "linux", none, true, ""},
		{"macOS", ModeVirtual, "darwin", nil, false, ""},
		{"off", ModeOff, "linux", none, false, ""},
		{"auto with a display", ModeAuto, "linux", native, false, ""},
		{"native with a display", ModeNative, "linux", native, false, ""},
		{"native without one", ModeNative, "linux", none, false, browser.CodeDisplayUnavailable},
	} {
		m := mk(c.mode, c.goos, c.env, "")
		l, err := m.Acquire(ctx, Request{Session: "s1", Headless: c.headless})
		if l != nil {
			t.Errorf("%s: got a virtual display", c.name)
		}
		if action.CodeOf(err) != c.code {
			t.Errorf("%s: error %v, want code %q", c.name, err, c.code)
		}
	}
	if m := mk(ModeAuto, "linux", native, ""); !m.Windowed() {
		t.Error("a native display does not count")
	}
	if m := mk(ModeAuto, "linux", none, ""); m.Windowed() {
		t.Error("auto without a display wants windows")
	}
	if m := mk(ModeVirtual, "linux", none, ""); !m.Windowed() {
		t.Error("virtual mode does not want windows")
	}

	// No Xvfb anywhere: the error names the package and the headless alternative.
	t.Setenv("PATH", t.TempDir())
	for _, mode := range []string{ModeAuto, ModeVirtual} {
		_, err := mk(mode, "linux", none, "").Acquire(ctx, Request{Session: "s1"})
		var ae *action.Error
		if !errors.As(err, &ae) || ae.Code != CodeXvfbNotFound || !strings.Contains(ae.Hint, "Xvfb") ||
			!strings.Contains(ae.Hint, "headless") || !strings.Contains(strings.ToLower(ae.Hint), "xvfb") {
			t.Errorf("%s without Xvfb: %#v", mode, err)
		}
	}
	// A configured Xvfb that is not there says so.
	_, err := mk(ModeAuto, "linux", none, "/nonexistent/Xvfb").Acquire(ctx, Request{Session: "s1"})
	if action.CodeOf(err) != CodeXvfbNotFound || !strings.Contains(err.Error(), "/nonexistent/Xvfb") {
		t.Errorf("a missing configured Xvfb: %v", err)
	}
	if _, err := New(Options{Mode: "sometimes", Dir: t.TempDir()}); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if _, err := New(Options{Dir: t.TempDir(), Size: Size{100, 100}}); err == nil {
		t.Error("a tiny size was accepted")
	}
}

// Sessions with the same screen share one display, counted by reference: the last release stops
// it and removes its socket, lock file and directory. The browser's environment points at the
// display and its private Xauthority file.
func TestSharedDisplayLifecycle(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	screen := Size{1536, 864}
	a := r.acquire(t, "s1", screen)
	b := r.acquire(t, "s2", screen)
	if a.Display() != b.Display() || a.PID() != b.PID() || !a.Shared() || a.Size() != screen || a.Mismatch() {
		t.Fatalf("leases %s/%d %s/%d", a.Display(), a.PID(), b.Display(), b.PID())
	}
	if a.Depth() != DefaultDepth {
		t.Errorf("depth %d", a.Depth())
	}

	// The environment.
	env := map[string]string{}
	for _, kv := range a.Env() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	if env["DISPLAY"] != a.Display() || env["XDG_SESSION_TYPE"] != "x11" || !filepath.IsAbs(env["XAUTHORITY"]) {
		t.Errorf("env %v", env)
	}
	for _, k := range []string{"WAYLAND_DISPLAY", "WAYLAND_SOCKET", "DISPLAY", "XAUTHORITY", "GDK_BACKEND", "QT_QPA_PLATFORM", "MOZ_ENABLE_WAYLAND"} {
		if !slices.Contains(a.UnsetEnv(), k) {
			t.Errorf("%s is not taken out of the inherited environment", k)
		}
	}
	if !slices.Equal(a.Args(), []string{"--ozone-platform=x11"}) {
		t.Errorf("args %v", a.Args())
	}
	dir := filepath.Dir(env["XAUTHORITY"])
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 || filepath.Dir(dir) != r.dir {
		t.Errorf("instance dir %s: %v %v", dir, fi.Mode(), err)
	}
	raw, _ := os.ReadFile(env["XAUTHORITY"])
	es, err := ParseXauthority(raw)
	num := strings.TrimPrefix(a.Display(), ":")
	if err != nil || len(es) != 2 || es[0].Family != FamilyLocal || es[0].Number != num || es[1].Family != FamilyWild {
		t.Errorf("Xauthority %+v %v", es, err)
	}
	if fi, _ := os.Stat(env["XAUTHORITY"]); fi.Mode().Perm() != 0o600 {
		t.Errorf("Xauthority mode %v", fi.Mode())
	}
	if a.Err() != nil {
		t.Errorf("a live display reports %v", a.Err())
	}

	// Status, live and from the records.
	st := r.m.Status()
	if len(st) != 1 || st[0].Display != a.Display() || !slices.Equal(st[0].Sessions, []string{"s1", "s2"}) || st[0].Size != "1536x864" {
		t.Errorf("status %+v", st)
	}
	rs, err := ReadStatus(r.dir)
	if err != nil || len(rs) != 1 || rs[0].PID != a.PID() || !slices.Equal(rs[0].Sessions, []string{"s1", "s2"}) {
		t.Errorf("recorded status %+v %v", rs, err)
	}

	sock := filepath.Join(r.x11Dir, "X"+num)
	lock := lockFile(r.lockDir, a.in.num)
	a.Release()
	a.Release() // twice does nothing
	if !alive(b.PID()) || b.Err() != nil {
		t.Fatal("the display stopped while a session still used it")
	}
	if rs, _ := ReadStatus(r.dir); len(rs) != 1 || !slices.Equal(rs[0].Sessions, []string{"s2"}) {
		t.Errorf("recorded status after one release %+v", rs)
	}
	b.Release()
	waitGone(t, b.PID())
	for _, p := range []string{sock, lock, dir} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind", p)
		}
	}
	if len(r.m.Status()) != 0 {
		t.Error("status lists a stopped display")
	}
	evs := r.events(t)
	if countType(evs, EventStarted, "") != 1 || countType(evs, EventStopped, "") != 1 || countType(evs, EventFailed, "") != 0 {
		t.Errorf("events %+v", evs)
	}
	var d map[string]any
	_ = json.Unmarshal(evs[0].Data, &d)
	if d["display"] != a.Display() || d["size"] != "1536x864" || d["shared"] != true {
		t.Errorf("started event %s", evs[0].Data)
	}

	// The next session gets a new display.
	c := r.acquire(t, "s3", screen)
	if c.PID() == a.PID() {
		t.Error("a stopped display was handed out")
	}
	c.Release()
}

// With display.size auto, a different persona screen gets its own display; with an explicit
// size, every session shares it and a different screen is flagged. Without sharing, every session
// gets its own.
func TestDisplaySizesAndSharing(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	a := r.acquire(t, "s1", Size{1920, 1080})
	b := r.acquire(t, "s2", Size{1366, 768})
	c := r.acquire(t, "s3", Size{}) // no persona: the default size
	if a.PID() == b.PID() || b.Size() != (Size{1366, 768}) || c.Size() != DefaultSize || c.PID() != a.PID() {
		t.Errorf("auto sizes: %v/%d %v/%d %v/%d", a.Size(), a.PID(), b.Size(), b.PID(), c.Size(), c.PID())
	}
	for _, l := range []*Lease{a, b, c} {
		l.Release()
	}

	fixed := newRig(t, fakeOK, func(o *Options) { o.Size = Size{1600, 900} })
	a = fixed.acquire(t, "s1", Size{1920, 1080})
	b = fixed.acquire(t, "s2", Size{1600, 900})
	if a.PID() != b.PID() || a.Size() != (Size{1600, 900}) || !a.Mismatch() || b.Mismatch() {
		t.Errorf("fixed size: %v mismatch %v, %v mismatch %v", a.Size(), a.Mismatch(), b.Size(), b.Mismatch())
	}
	a.Release()
	b.Release()

	own := newRig(t, fakeOK, func(o *Options) { o.Share = false })
	a = own.acquire(t, "s1", Size{1920, 1080})
	b = own.acquire(t, "s2", Size{1920, 1080})
	if a.PID() == b.PID() || a.Display() == b.Display() || a.Shared() {
		t.Errorf("per-session displays share: %s %s", a.Display(), b.Display())
	}
	a.Release()
	if !alive(b.PID()) {
		t.Error("releasing one session's display stopped another's")
	}
	b.Release()
	waitGone(t, b.PID())
}

// Many sessions starting at once share one display, and all of them releasing stops it.
func TestConcurrentAcquire(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	var wg sync.WaitGroup
	leases := make([]*Lease, 8)
	for i := range leases {
		wg.Go(func() {
			l, err := r.m.Acquire(context.Background(), Request{Session: "s" + string(rune('a'+i)), Screen: Size{1440, 900}})
			if err != nil {
				t.Error(err)
				return
			}
			leases[i] = l
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	for _, l := range leases[1:] {
		if l.PID() != leases[0].PID() {
			t.Fatalf("two displays for one size: %d %d", l.PID(), leases[0].PID())
		}
	}
	for _, l := range leases {
		wg.Go(l.Release)
	}
	wg.Wait()
	waitGone(t, leases[0].PID())
	if countType(r.events(t), EventStarted, "") != 1 || countType(r.events(t), EventStopped, "") != 1 {
		t.Errorf("events %+v", r.events(t))
	}
	if ds := instanceDirs(t, r.dir); len(ds) != 0 {
		t.Errorf("directories left: %v", ds)
	}
}

// A display that dies is marked dead: its leases report DISPLAY_LOST, display.failed goes to the
// daemon and to each session on it, what the server left is removed, and the next session gets a
// new display.
func TestCrashedDisplay(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	a := r.acquire(t, "s1", Size{1920, 1080})
	b := r.acquire(t, "s2", Size{1920, 1080})
	num, pid := a.in.num, a.PID()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.Lost():
	case <-time.After(10 * time.Second):
		t.Fatal("the crash was not noticed")
	}
	for _, l := range []*Lease{a, b} {
		var ae *action.Error
		if err := l.Err(); !errors.As(err, &ae) || ae.Code != CodeLost || !strings.Contains(ae.Message, a.Display()) || ae.Hint == "" {
			t.Errorf("lease error %#v", err)
		}
	}
	evs := r.events(t)
	if countType(evs, EventFailed, "") != 1 || countType(evs, EventFailed, "s1") != 1 || countType(evs, EventFailed, "s2") != 1 {
		t.Errorf("events %+v", evs)
	}
	for _, e := range evs {
		if e.Type == EventFailed && e.Session == "" {
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			if d["code"] != string(CodeLost) || d["display"] != a.Display() || len(d["sessions"].([]any)) != 2 {
				t.Errorf("failed event %s", e.Data)
			}
		}
	}
	// The killed server left its socket and lock file; they name it, so they go.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err1 := os.Lstat(lockFile(r.lockDir, num))
		_, err2 := os.Lstat(filepath.Join(r.x11Dir, "X"+a.Display()[1:]))
		if errors.Is(err1, os.ErrNotExist) && errors.Is(err2, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the crashed server's lock file or socket was left")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(r.m.Status()) != 0 {
		t.Errorf("status lists a dead display: %+v", r.m.Status())
	}
	c := r.acquire(t, "s3", Size{1920, 1080})
	if c.PID() == pid || c.Err() != nil {
		t.Error("the dead display was handed out again")
	}
	a.Release()
	b.Release()
	if !alive(c.PID()) {
		t.Error("releasing leases of the dead display stopped the new one")
	}
	c.Release()
	waitGone(t, c.PID())
	if n := countType(r.events(t), EventStopped, ""); n != 1 {
		t.Errorf("%d stopped events", n)
	}
}

// A server that ignores SIGTERM is killed after the grace, and what it left is removed.
func TestStopEscalatesToKill(t *testing.T) {
	r := newRig(t, fakeIgnoreTerm, nil)
	l := r.acquire(t, "s1", Size{1920, 1080})
	num, pid := l.in.num, l.PID()
	start := time.Now()
	l.Release()
	waitGone(t, pid)
	if time.Since(start) < 250*time.Millisecond {
		t.Error("the server was killed before its grace")
	}
	if _, err := os.Lstat(lockFile(r.lockDir, num)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the lock file was left")
	}
	if _, err := os.Lstat(filepath.Join(r.x11Dir, "X"+l.Display()[1:])); !errors.Is(err, os.ErrNotExist) {
		t.Error("the socket was left")
	}
}

// Start failures are DISPLAY_START_FAILED with the server's words, published, and leave nothing.
func TestStartFailures(t *testing.T) {
	for _, c := range []struct {
		mode string
		want string
	}{
		{fakeExitEarly, "fake failure for the test"},
		{fakeNeverReady, "did not report a display"},
		{fakeBadCookie, "No protocol specified"},
	} {
		t.Run(c.mode, func(t *testing.T) {
			r := newRig(t, c.mode, func(o *Options) { o.StartTimeout = 1500 * time.Millisecond })
			l, err := r.m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
			var ae *action.Error
			if l != nil || !errors.As(err, &ae) || ae.Code != CodeStartFailed || !strings.Contains(ae.Message+" "+err.Error(), c.want) {
				t.Fatalf("got %v %#v", l, err)
			}
			evs := r.events(t)
			if countType(evs, EventFailed, "") != 1 || countType(evs, EventFailed, "s1") != 1 {
				t.Errorf("events %+v", evs)
			}
			if ds := instanceDirs(t, r.dir); len(ds) != 0 {
				t.Errorf("directories left: %v", ds)
			}
			locks, _ := filepath.Glob(filepath.Join(r.lockDir, ".X*-lock"))
			if len(locks) != 0 {
				t.Errorf("lock files left: %v", locks)
			}
		})
	}
}

// Close stops every display, leased or not; nothing starts afterwards.
func TestManagerClose(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	a := r.acquire(t, "s1", Size{1920, 1080})
	b := r.acquire(t, "s2", Size{1366, 768})
	r.m.Close()
	for _, l := range []*Lease{a, b} {
		if alive(l.PID()) {
			t.Errorf("display %s still runs", l.Display())
		}
	}
	a.Release()
	b.Release()
	if n := countType(r.events(t), EventStopped, ""); n != 2 {
		t.Errorf("%d stopped events", n)
	}
	if _, err := r.m.Acquire(context.Background(), Request{Session: "s3"}); action.CodeOf(err) != CodeStartFailed {
		t.Errorf("acquire after close: %v", err)
	}
	if ds := instanceDirs(t, r.dir); len(ds) != 0 {
		t.Errorf("directories left: %v", ds)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]Size{"1920x1080": {1920, 1080}, " 1366X768 ": {1366, 768}, "640x480": {640, 480}} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "auto", "1920", "1920x", "x1080", "100x100", "99999x1080", "1920x1080x24", "-1x5"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("%q parsed", in)
		}
	}
}

func TestStartRefusesLinkedDir(t *testing.T) {
	link := filepath.Join(t.TempDir(), "display")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, fakeOK, func(o *Options) { o.Dir = link })
	l, err := r.m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
	if l != nil || action.CodeOf(err) != CodeStartFailed || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("got %v %v", l, err)
	}
}
