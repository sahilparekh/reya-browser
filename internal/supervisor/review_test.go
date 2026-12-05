package supervisor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// Close while a crashed browser waits for its restart returns the last
// browser's close report (its pid, confirmed gone) and publishes
// browser.exited with reason closed, so callers and event consumers see the
// session's browser end.
func TestReviewCloseDuringBackoffReportsTheLastBrowser(t *testing.T) {
	release := make(chan struct{})
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Backoff = func(int) time.Duration { close(release); return time.Hour }
	})
	old := h.crash(t, 1)
	<-release
	h.waitState(t, StateRestarting)
	rep, err := h.s.Close(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ConfirmedGone || rep.PID != old.Browser.PID() {
		t.Errorf("Close during backoff returned %+v; the browser (pid %d) is gone but the report says nothing", rep, old.Browser.PID())
	}
	timeout := time.After(3 * time.Second)
	for {
		select {
		case e := <-h.sub.C():
			if e.Type != EventExited {
				continue
			}
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			if d["reason"] == ReasonClosed {
				return
			}
		case <-timeout:
			t.Fatal("no browser.exited{reason:closed} after Close during a restart backoff")
		}
	}
}

// The stray pass spares a profile that a live daemon's record names even
// when its processes are not descendants of the sweeping process (the
// existing test's bystanders are all this process's children, so the
// descendant exclusion alone keeps them alive), and does end a real stray.
func TestReviewSweepSparesBusyProfilesThatAreNotDescendants(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	self := bystander(t, filepath.Join(t.TempDir(), "stand-in-daemon")) // has no children
	busyDir := filepath.Join(root, "profiles", "busy")
	busy := bystander(t, busyDir)
	stray := bystander(t, filepath.Join(root, "profiles", "stray"))
	outside := bystander(t, filepath.Join(t.TempDir(), "elsewhere"))
	rec := proc.RunRecord{Session: "busy", PID: busy, PGID: busy, UserDataDir: busyDir, Exe: fakebrowser.Path(t),
		DaemonPID: busy, StartedAt: time.Now(), Owned: true}
	if err := proc.WriteRunRecord(filepath.Join(runDir, proc.RunRecordSubdir), rec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := SweepOrphans(ctx, SweepOptions{RunDir: runDir, Roots: []string{root}, Self: self,
		TermGrace: 500 * time.Millisecond, KillGrace: time.Second})
	if err != nil {
		t.Fatalf("SweepOrphans: %v (%+v)", err, res)
	}
	if !alive(busy) {
		t.Error("the sweep ended a browser in a profile a live daemon owns")
	}
	if !alive(outside) || !alive(self) {
		t.Error("the sweep ended a process outside the managed roots")
	}
	if alive(stray) {
		t.Error("a stray in a managed profile survived the sweep")
	}
	if len(res.Reaped) != 1 || res.Reaped[0].PID != stray {
		t.Errorf("reaped = %+v", res.Reaped)
	}
}
