//go:build linux

package display

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
)

// Tests with the real Xvfb. They skip when it is not installed, unless REYA_TEST_XVFB=1 (CI),
// which makes a missing Xvfb a failure.

const requireXvfbEnv = "REYA_TEST_XVFB"

func requireXvfb(t *testing.T) string {
	t.Helper()
	p, err := FindXvfb("")
	if err != nil {
		if os.Getenv(requireXvfbEnv) == "1" {
			t.Fatalf("%s=1 but Xvfb cannot be found: %v", requireXvfbEnv, err)
		}
		t.Skip("Xvfb is not installed")
	}
	return p
}

func realManager(t *testing.T, mod func(*Options)) (*Manager, *events.Broker, string) {
	t.Helper()
	requireXvfb(t)
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	dir := filepath.Join(t.TempDir(), "display")
	o := Options{Mode: ModeVirtual, Share: true, Dir: dir, Bus: bus, StartTimeout: 30 * time.Second}
	if mod != nil {
		mod(&o)
	}
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, bus, dir
}

func procEnviron(t *testing.T, pid int) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for kv := range bytes.SplitSeq(raw, []byte{0}) {
		if k, v, ok := strings.Cut(string(kv), "="); ok {
			env[k] = v
		}
	}
	return env
}

func procArgs(t *testing.T, pid int) []string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
}

// A real Xvfb: started with -displayfd, reachable only on its Unix socket and only with its
// cookie, in its own process group with a parent-death signal, listed in the status, and gone
// with its socket once released.
func TestRealXvfbLifecycle(t *testing.T) {
	m, bus, dir := realManager(t, nil)
	l, err := m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1536, 864}})
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		t.Fatal("no virtual display in virtual mode")
	}
	pid, num := l.PID(), l.in.num
	t.Logf("Xvfb pid %d on %s", pid, l.Display())
	args := procArgs(t, pid)
	for _, want := range [][]string{{"-displayfd", "3"}, {"-nolisten", "tcp"}, {"-auth", l.in.auth}, {"-screen", "0", "1536x864x24"}} {
		i := slices.Index(args, want[0])
		if i < 0 || i+len(want) > len(args) || !slices.Equal(args[i:i+len(want)], want) {
			t.Errorf("argv %q lacks %q", args, want)
		}
	}
	if pg, err := syscall.Getpgid(pid); err != nil || pg != pid {
		t.Errorf("process group %d (%v), want its own", pg, err)
	}
	sock := filepath.Join(DefaultX11Dir, "X"+strconv.Itoa(num))
	if fi, err := os.Lstat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket %s: %v", sock, err)
	}

	// Only with the cookie.
	try := func(cookie []byte) error {
		c, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			return err
		}
		defer c.Close()
		return xSetup(c, cookie, 5*time.Second)
	}
	if err := try(l.in.cookie); err != nil {
		t.Errorf("the cookie was refused: %v", err)
	}
	if err := try(make([]byte, 16)); err == nil {
		t.Error("a wrong cookie was accepted")
	}
	// Not on TCP.
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(6000+num), time.Second); err == nil {
		c.Close()
		t.Error("the display listens on TCP")
	}
	// Detection sees it as a display (DISPLAY plus a socket that answers).
	if n := detect(probeEnv{goos: "linux", getenv: envOf(map[string]string{"DISPLAY": l.Display()})}); n.Kind != KindX11 {
		t.Errorf("detect: %+v", n)
	}
	if st, err := ReadStatus(dir); err != nil || len(st) != 1 || st[0].PID != pid || st[0].Size != "1536x864" {
		t.Errorf("status %+v %v", st, err)
	}

	l.Release()
	waitGone(t, pid)
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Error("the socket was left")
	}
	if _, err := os.Lstat(lockFile("/tmp", num)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the lock file was left")
	}
	evs, _, _ := bus.ReadSince(events.Filter{Session: events.AllSessions}, 0, 100)
	if countType(evs, EventStarted, "") != 1 || countType(evs, EventStopped, "") != 1 {
		t.Errorf("events %+v", evs)
	}
}

// A real Xvfb killed outright is noticed, what it left in /tmp is removed, and the next request
// gets a new one.
func TestRealXvfbCrash(t *testing.T) {
	m, bus, _ := realManager(t, nil)
	l, err := m.Acquire(context.Background(), Request{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	num := l.in.num
	if err := syscall.Kill(l.PID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Lost():
	case <-time.After(10 * time.Second):
		t.Fatal("the crash was not noticed")
	}
	var ae interface{ Error() string }
	if ae = l.Err(); ae == nil || !strings.Contains(ae.Error(), "ended unexpectedly") {
		t.Errorf("lease error %v", ae)
	}
	evs, _, _ := bus.ReadSince(events.Filter{Session: "s1", Types: []string{EventFailed}}, 0, 10)
	if len(evs) != 1 {
		t.Errorf("session events %+v", evs)
	}
	if _, err := os.Lstat(lockFile("/tmp", num)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the killed server's lock file was left")
	}
	l2, err := m.Acquire(context.Background(), Request{Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if l2.PID() == l.PID() || l2.Err() != nil {
		t.Error("no new display after the crash")
	}
	l.Release()
	l2.Release()
}

// A real Xvfb left by a process that died is reaped by the next Manager.
func TestRealXvfbReaped(t *testing.T) {
	m1, _, dir := realManager(t, nil)
	l, err := m1.Acquire(context.Background(), Request{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	// Pretend its owner died: another start time for this pid.
	rp := filepath.Join(l.in.dir, recordFile)
	b, _ := os.ReadFile(rp)
	var r record
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	r.OwnerStart++
	b, _ = json.Marshal(r)
	if err := os.WriteFile(rp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if !verifiedServer(&r) {
		t.Fatalf("the real server is not verified: %+v", r)
	}
	if _, err := New(Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	waitGone(t, l.PID())
	if _, err := os.Stat(l.in.dir); !errors.Is(err, os.ErrNotExist) {
		t.Error("its directory was left")
	}
	l.Release()
}

// A headed Chrome on the virtual display: it gets the display's DISPLAY and XAUTHORITY and none
// of the inherited Wayland variables, the X11 platform switch, and its window where and as large
// as it was asked, inside the display.
func TestRealHeadedChromeOnVirtualDisplay(t *testing.T) {
	m, _, _ := realManager(t, nil)
	o := chrometest.Options(t, nil)
	browserslot.Acquire(t)
	t.Setenv("WAYLAND_DISPLAY", "wayland-not-here")
	t.Setenv("DISPLAY", ":12345")
	screen := Size{1536, 864}
	l, err := m.Acquire(context.Background(), Request{Session: "s1", Screen: screen})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	o.Headless = false
	o.Window = browser.Size{Width: 1280, Height: 800}
	o.Position = &browser.Point{X: 24, Y: 16}
	o.Env = append(o.Env, l.Env()...)
	o.UnsetEnv = l.UnsetEnv()
	o.EngineArgs = append(o.EngineArgs, l.Args()...)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	b, err := launcher.Launch(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background(), launcher.CloseOptions{})

	env := procEnviron(t, b.PID())
	if env["DISPLAY"] != l.Display() || env["XAUTHORITY"] != l.in.auth || env["XDG_SESSION_TYPE"] != "x11" {
		t.Errorf("browser env DISPLAY=%q XAUTHORITY=%q XDG_SESSION_TYPE=%q", env["DISPLAY"], env["XAUTHORITY"], env["XDG_SESSION_TYPE"])
	}
	if _, ok := env["WAYLAND_DISPLAY"]; ok {
		t.Error("WAYLAND_DISPLAY reached the browser")
	}
	if !slices.Contains(procArgs(t, b.PID()), "--ozone-platform=x11") {
		t.Error("no --ozone-platform=x11")
	}
	// This process keeps its own environment.
	if os.Getenv("DISPLAY") != ":12345" {
		t.Error("the daemon's DISPLAY changed")
	}

	conn := b.Conn().Browser()
	tgt, err := cdproto.Call(ctx, conn, target.CreateTarget, target.CreateTargetParams{URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	var w cdpbrowser.GetWindowForTargetResult
	deadline := time.Now().Add(10 * time.Second)
	for {
		w, err = cdproto.Call(ctx, conn, cdpbrowser.GetWindowForTarget, cdpbrowser.GetWindowForTargetParams{TargetID: tgt.TargetID})
		if err == nil && w.Bounds != nil && w.Bounds.Width > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || w.Bounds == nil {
		t.Fatalf("window bounds: %v", err)
	}
	bd := w.Bounds
	var left, top int64
	if bd.Left != nil {
		left = *bd.Left
	}
	if bd.Top != nil {
		top = *bd.Top
	}
	t.Logf("window %dx%d at %d,%d state %s on a %s display (asked for 1280x800 at 24,16)", bd.Width, bd.Height, left, top, bd.WindowState, screen)
	if bd.Width != 1280 || bd.Height != 800 {
		t.Errorf("window %dx%d, want 1280x800", bd.Width, bd.Height)
	}
	if left < 0 || top < 0 || left+bd.Width > int64(screen.Width) || top+bd.Height > int64(screen.Height) {
		t.Errorf("window %dx%d at %d,%d is not inside the %s display", bd.Width, bd.Height, left, top, screen)
	}
}
