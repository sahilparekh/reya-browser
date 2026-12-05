//go:build linux

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// requireXvfb skips without Xvfb, unless REYA_TEST_XVFB=1 (CI), which makes it a failure.
func requireXvfb(t *testing.T) {
	t.Helper()
	if _, err := display.FindXvfb(""); err != nil {
		if os.Getenv("REYA_TEST_XVFB") == "1" {
			t.Fatalf("REYA_TEST_XVFB=1 but Xvfb cannot be found: %v", err)
		}
		t.Skip("Xvfb is not installed")
	}
}

func browserEnv(t *testing.T, pid int) map[string]string {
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

// A headed session on a machine without a display, through the whole session start: the service
// starts a virtual display the size of the persona's screen, the browser runs on it with its own
// DISPLAY and XAUTHORITY, the session is told, and closing the last session stops the display. A
// display that dies ends its sessions with DISPLAY_LOST, and the next session gets a new one.
func TestHeadedSessionOnVirtualDisplay(t *testing.T) {
	requireXvfb(t)
	path := chrometest.Require(t)
	browserslot.Acquire(t)
	// Whatever this machine has, the session must use the virtual display only.
	t.Setenv("WAYLAND_DISPLAY", "wayland-not-here")
	t.Setenv("DISPLAY", "")

	root, err := os.MkdirTemp("", "rbdisp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	// auto: no display here, so headed sessions get a virtual one. browser.headless = false asks
	// for headed sessions, as an operator on a server would.
	cfg.Display.Mode, cfg.Browser.Headless = "auto", "false"
	lo := launcher.Options{StartTimeout: 90 * time.Second}
	if os.Getenv("REYA_TEST_CHROME_NO_SANDBOX") == "1" {
		lo.ExtraArgs, lo.AllowUnsafeArgs = []string{"--no-sandbox"}, true
	}
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true, Launch: lo,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: path}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		svc.Close(ctx)
	})
	if svc.Displays().Native().Found() {
		t.Skip("this machine has a display; the test needs one without")
	}
	sub := svc.Bus().Subscribe(events.Filter{Session: events.AllSessions, Types: []string{"display.*", "browser.crashed"}}, 256)
	defer sub.Close()
	caller := session.Caller{Owner: "agent"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	ss, notices, err := svc.Manager().Create(ctx, caller, session.Config{Name: "headed"})
	if err != nil {
		t.Fatal(err)
	}
	info := ss.Info()
	if info.Headless {
		t.Fatal("the session runs headless")
	}
	st := svc.Displays().Status()
	if len(st) != 1 || !slices.Equal(st[0].Sessions, []string{ss.ID()}) {
		t.Fatalf("displays %+v", st)
	}
	rt := svc.Session(ss.ID())
	rt.x.mu.Lock()
	persona := rt.x.persona
	rt.x.mu.Unlock()
	if persona == nil {
		t.Fatal("no persona")
	}
	if want := fmt.Sprintf("%dx%d", persona.Screen.Width, persona.Screen.Height); st[0].Size != want {
		t.Errorf("display %s, persona screen %s", st[0].Size, want)
	}
	if !rt.onVirtualDisplay() {
		t.Error("the session does not know it runs on a virtual display")
	}
	var noticed bool
	for _, n := range notices {
		noticed = noticed || (n.Type == NoticeDisplay && strings.Contains(n.Text, st[0].Display))
	}
	if !noticed {
		t.Errorf("no display notice in %+v", notices)
	}
	env := browserEnv(t, info.PID)
	if env["DISPLAY"] != st[0].Display || !strings.HasPrefix(env["XAUTHORITY"], DisplayDir(dirs)+"/") {
		t.Errorf("browser DISPLAY=%q XAUTHORITY=%q", env["DISPLAY"], env["XAUTHORITY"])
	}
	if _, ok := env["WAYLAND_DISPLAY"]; ok {
		t.Error("WAYLAND_DISPLAY reached the browser")
	}
	if rs, err := display.ReadStatus(DisplayDir(dirs)); err != nil || len(rs) != 1 || rs[0].PID != st[0].PID {
		t.Errorf("recorded status %+v %v", rs, err)
	}

	// The last session closing stops the display.
	if _, _, err := svc.CloseSession(ctx, caller, "headed", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(svc.Displays().Status()) == 0 }, "the display to stop")
	if p, err := os.FindProcess(st[0].PID); err == nil && p.Signal(syscall.Signal(0)) == nil {
		// It may be a zombie for a moment; give it time.
		waitFor(t, func() bool { return p.Signal(syscall.Signal(0)) != nil || isZombie(st[0].PID) }, "Xvfb to end")
	}

	// A display that dies takes its session down with DISPLAY_LOST.
	ss2, _, err := svc.Manager().Create(ctx, caller, session.Config{Name: "victim"})
	if err != nil {
		t.Fatal(err)
	}
	st = svc.Displays().Status()
	if len(st) != 1 {
		t.Fatalf("displays %+v", st)
	}
	if err := syscall.Kill(st[0].PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		i := ss2.Info()
		return i.State == session.StateCrashed && strings.Contains(i.Error, "virtual display")
	}, "the session to end with the display")
	var failed, crashed bool
	deadline := time.After(20 * time.Second)
	for !(failed && crashed) {
		select {
		case e := <-sub.C():
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			switch {
			case e.Type == display.EventFailed && e.Session == ss2.ID() && d["code"] == string(display.CodeLost):
				failed = true
			case e.Type == "browser.crashed" && e.Session == ss2.ID() && d["code"] == string(display.CodeLost):
				crashed = true
			}
		case <-deadline:
			t.Fatalf("events: display.failed %v, browser.crashed %v", failed, crashed)
		}
	}
	// A new session gets a new display.
	ss3, _, err := svc.Manager().Create(ctx, caller, session.Config{Name: "after"})
	if err != nil {
		t.Fatal(err)
	}
	if st3 := svc.Displays().Status(); len(st3) != 1 || st3[0].PID == st[0].PID || !slices.Contains(st3[0].Sessions, ss3.ID()) {
		t.Errorf("displays after the crash %+v", st3)
	}
}

func isZombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	i := bytes.LastIndexByte(b, ')')
	return i > 0 && i+2 < len(b) && b[i+2] == 'Z'
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
