package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

func TestSweepOrphans(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	mine := h.create(t, a, Config{Name: "mine"})
	root := h.o.EphemeralRoot
	mk := func(name string) string {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(d, profile.UserDataDir), 0o700); err != nil {
			t.Fatal(err)
		}
		return d
	}
	stale := mk("s_aaaaaa")
	locked := mk("s_bbbbbb")
	lock, held, err := profile.TryLock(filepath.Join(locked, profile.LockFile))
	if err != nil || held {
		t.Fatal(err, held)
	}
	defer lock.Unlock()
	strayDir := mk("s_cccccc")
	strayPID := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+filepath.Join(strayDir, profile.UserDataDir))
	other := mk("not-a-session")
	outside := t.TempDir()
	link := filepath.Join(root, "s_dddddd")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	res, err := h.m.SweepOrphans(ctxT(t))
	if err != nil {
		t.Fatalf("sweep: %v (%+v)", err, res)
	}
	if present(stale) || present(strayDir) {
		t.Errorf("stale directories kept: %v", res.EphemeralDirs)
	}
	for _, keep := range []string{locked, other, link, outside, filepath.Join(root, mine.ID())} {
		if !present(keep) {
			t.Errorf("%s was removed", keep)
		}
	}
	if len(res.Browsers.Reaped) != 1 || res.Browsers.Reaped[0].PID != strayPID {
		t.Errorf("browsers = %+v", res.Browsers)
	}
	if p, err := proc.Info(strayPID); err == nil && !p.Zombie {
		t.Errorf("the stray browser %d still runs", strayPID)
	}
	if mine.State() != StateReady {
		t.Error("our own session was touched")
	}
	h.event(t, profile.EventOrphansSwept, "")
}
