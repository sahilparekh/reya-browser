package profile

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func TestForceCloseRefusesForeignPaths(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "work", UserDataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.Root(), "linked")
	permtest.Symlink(t, filepath.Join(outside, "work"), link)
	roots := []string{s.Root()}
	for _, dir := range []string{
		"", "/", "/tmp/x", "relative/user-data", s.Root(),
		filepath.Join(s.Root(), "work"),
		filepath.Join(s.Root(), "work", UserDataDir, "Default"),
		filepath.Join(s.Root(), "a", "b", UserDataDir),
		filepath.Join(s.Root(), "..", "work", UserDataDir),
		filepath.Join(outside, "work", UserDataDir),
		filepath.Join(link, UserDataDir),
	} {
		_, err := ForceCloseDir(context.Background(), dir, roots, ForceCloseOptions{})
		if err == nil {
			t.Errorf("ForceCloseDir(%q) was not refused", dir)
			continue
		}
		wantCode(t, err, CodePathRefused)
	}
	// A root that is too wide is never used.
	home, _ := os.UserHomeDir()
	if home != "" {
		_, err := ForceCloseDir(context.Background(), filepath.Join(home, "x", UserDataDir), []string{home}, ForceCloseOptions{})
		wantCode(t, err, CodePathRefused)
	}
	_, err := s.ForceClose(context.Background(), "../work", ForceCloseOptions{})
	wantCode(t, err, CodeNameInvalid)
	_, err = s.ForceClose(context.Background(), "nope", ForceCloseOptions{})
	wantCode(t, err, CodeNotFound)
}

func TestForceCloseEndsOnlyThatProfile(t *testing.T) {
	unixLocks(t)
	s, bus := newStore(t)
	sub := bus.Subscribe(events.Filter{Session: events.AllSessions, Types: []string{EventForceClosed}}, 16)
	defer sub.Close()
	for _, n := range []string{"work", "other", "work2"} {
		mustCreate(t, s, n)
	}
	ud := func(n string) string { return filepath.Join(s.Root(), n, UserDataDir) }
	host, _ := os.Hostname()
	victims := []*fakechrome.Proc{
		fakechrome.Start(t, fakechrome.Options{UserDataDir: ud("work"), Children: 1}),
		fakechrome.Start(t, fakechrome.Options{UserDataDir: ud("work"), IgnoreTERM: true}),
	}
	bystanders := []*fakechrome.Proc{
		fakechrome.Start(t, fakechrome.Options{UserDataDir: ud("other")}),
		fakechrome.Start(t, fakechrome.Options{UserDataDir: ud("work2")}),
	}
	singleton(t, ud("work"), host, victims[0].PID)
	singleton(t, ud("other"), host, bystanders[0].PID)

	start := time.Now()
	res, err := s.ForceClose(context.Background(), "work", ForceCloseOptions{TermGrace: time.Second, KillGrace: 2 * time.Second})
	if err != nil {
		t.Fatalf("ForceClose: %v (%+v)", err, res)
	}
	// The graces add up to 3 s; the bound only catches an unbounded wait, with room for a
	// loaded machine.
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("took %s", took)
	}
	if !res.ConfirmedGone || res.Profile != "work" || len(res.LocksCleared) != 4 {
		t.Fatalf("result = %+v", res)
	}
	byKill := false
	for _, p := range res.PIDs {
		if p.PID == victims[1].PID && p.EndedBy == proc.EndedBySIGKILL {
			byKill = true
		}
	}
	if !byKill {
		t.Errorf("the process ignoring SIGTERM was not reported as ended by SIGKILL: %+v", res.PIDs)
	}
	for _, v := range victims {
		if !v.Wait(5 * time.Second) {
			t.Errorf("pid %d still runs", v.PID)
		}
	}
	for _, b := range bystanders {
		if b.Exited() {
			t.Errorf("bystander pid %d was ended", b.PID)
		}
	}
	if left := lockFilesLeft(t, ud("other")); len(left) != 4 {
		t.Errorf("another profile's locks were touched: left %v", left)
	}
	if d := waitEvent(t, sub, EventForceClosed); d["profile"] != "work" || d["confirmed_gone"] != true {
		t.Errorf("event = %v", d)
	}
	if res.Summary == "" {
		t.Error("no summary")
	}
}
