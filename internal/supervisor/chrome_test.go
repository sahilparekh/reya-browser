package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

func TestChromeCrashRestartsAndRestoresTabs(t *testing.T) {
	chrometest.Require(t)
	site := testsite.Start(t)
	lo := chrometest.Options(t, site)
	lo.EphemeralRoot = ""
	lo.UserDataDir = filepath.Join(lo.ManagedRoots[0], "profiles", "work")
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	h := &harness{bus: bus, sub: bus.Subscribe(events.Filter{Session: session}, 4096)}
	t.Cleanup(h.sub.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := Start(ctx, Options{
		Session: session, Launch: lo, Restart: RestartOnCrash, RestoreTabs: true, Bus: bus,
		RunDir: filepath.Join(lo.ManagedRoots[0], "run"), Backoff: func(int) time.Duration { return 10 * time.Millisecond },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.s = s
	t.Cleanup(func() { _, _ = s.Close(context.Background(), false) })

	old := h.instance(t)
	if _, err := old.Targets.Open(ctx, "https://app.test/", targets.OpenOptions{}); err != nil {
		t.Fatal(err)
	}
	isApp := func(i targets.Info) bool { return i.Type == "page" && i.URL == "https://app.test/" }
	if _, err := old.Targets.WaitFor(ctx, isApp); err != nil {
		t.Fatalf("the tab never showed its URL: %v", err)
	}
	if err := syscall.Kill(old.Browser.PID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if d := h.event(t, EventCrashed); d["signal"] != syscall.SIGKILL.String() {
		t.Errorf("crashed = %v", d)
	}
	h.event(t, EventRestarted)
	h.waitState(t, StateRunning)
	inst := h.instance(t)
	if inst.Browser.PID() == old.Browser.PID() || inst.Browser.UserDataDir() != lo.UserDataDir {
		t.Errorf("restarted pid %d into %s", inst.Browser.PID(), inst.Browser.UserDataDir())
	}
	if _, err := inst.Targets.WaitFor(ctx, isApp); err != nil {
		t.Errorf("the tab was not restored: %v", err)
	}

	// The end of the lifecycle: a graceful close leaves nothing behind but
	// the persistent profile.
	rep, err := s.Close(ctx, false)
	if err != nil || !rep.ConfirmedGone || rep.PID != inst.Browser.PID() || rep.RemovedUserDataDir {
		t.Fatalf("Close = %+v, %v", rep, err)
	}
	if d := h.event(t, EventExited); d["reason"] != ReasonClosed {
		t.Errorf("exited = %v", d)
	}
	if left := remaining(t, lo.UserDataDir); len(left) != 0 {
		t.Errorf("processes left: %v", left)
	}
	if recs, _ := proc.ReadRunRecords(filepath.Join(lo.ManagedRoots[0], "run", proc.RunRecordSubdir)); len(recs) != 0 {
		t.Errorf("run records left: %+v", recs)
	}
	if _, err := os.Stat(filepath.Join(lo.UserDataDir, "Local State")); err != nil {
		t.Errorf("the persistent profile is gone: %v", err)
	}
}

func TestChromeKilledDaemonLeavesNoBrowser(t *testing.T) {
	path := chrometest.Require(t)
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	lo := chrometest.Options(t, nil)
	_, udd := orphanOf(t, daemonConfig{RunDir: runDir, Root: root, Chrome: path, ExtraArgs: lo.ExtraArgs})

	// The browser notices its pipe closed (and on Linux the kernel kills it
	// with its parent): nothing of it should be left after a moment.
	deadline := time.Now().Add(10 * time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for len(remaining(t, udd)) > 0 && time.Now().Before(deadline) {
		<-tick.C
	}
	if left := remaining(t, udd); len(left) != 0 {
		t.Errorf("browser processes outlived their daemon: %v", left)
	}
	// The next daemon's sweep only finds a stale record.
	res, err := SweepOrphans(context.Background(), SweepOptions{RunDir: runDir, Roots: []string{root}})
	if err != nil || len(res.Reaped) != 0 || len(res.StaleRecords) != 1 {
		t.Errorf("sweep = %+v, %v", res, err)
	}
}
