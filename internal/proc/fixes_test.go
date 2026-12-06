package proc

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

func lockedDir(t *testing.T, pid string) (string, func() (string, error)) {
	t.Helper()
	dir := t.TempDir()
	host := hostname(t)
	permtest.Symlink(t, host+"-"+pid, filepath.Join(dir, LockFileName))
	return dir, func() (string, error) { return host, nil }
}

// TestLockKeptForLiveBrowserWithOtherSpelling: a live Chrome started by hand with a relative or
// differently cased --user-data-dir keeps its lock, because its executable is a browser.
func TestLockKeptForLiveBrowserWithOtherSpelling(t *testing.T) {
	unixLocks(t)
	for _, args := range [][]string{
		{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "--user-data-dir=profiles/work"},
		{"/opt/google/chrome/chrome", "--user-data-dir=/DATA/Profiles/WORK"},
		{"/usr/lib/chromium/chromium"},
	} {
		dir, host := lockedDir(t, "4242")
		sys := newMemSys(Process{PID: 4242, PPID: 1, Start: 7, Args: args})
		res, err := clearStaleLocks(sys, dir, LockOptions{}, host)
		if err != nil || res.Status != LockHeld {
			t.Errorf("%q: got %+v %v, want held", args, res, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, LockFileName)); err != nil {
			t.Errorf("%q: lock removed", args)
		}
	}
}

// TestLockClearedForNonBrowserReusedPID: a live pid that is clearly another program is a reused
// pid, so the lock is stale.
func TestLockClearedForNonBrowserReusedPID(t *testing.T) {
	unixLocks(t)
	dir, host := lockedDir(t, "4242")
	sys := newMemSys(Process{PID: 4242, PPID: 1, Start: 7, Exe: "/usr/sbin/sshd", Args: []string{"/usr/sbin/sshd", "-D"}})
	res, err := clearStaleLocks(sys, dir, LockOptions{}, host)
	if err != nil || res.Status != LockCleared {
		t.Fatalf("got %+v %v, want cleared", res, err)
	}
}

// TestKillInexactListingNeverSignals: when only a joined command line is known (the `ps`
// fallback), matches are reported with a note and an error code, and nothing is signalled.
func TestKillInexactListingNeverSignals(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/my work")
	sys := newMemSys(
		Process{PID: 6000, PPID: 1, Cmdline: "/chrome --user-data-dir=" + dir + " --no-first-run"},
		Process{PID: 6001, PPID: 6000, Cmdline: "/chrome --type=renderer"},
	)
	rep, err := killByUserDataDir(context.Background(), sys, dir, withRoots(fastKill, testpath.Abs("/managed")))
	if action.CodeOf(err) != CodeInexactListing {
		t.Fatalf("err = %v, want %s", err, CodeInexactListing)
	}
	if s := sys.sent(); len(s) != 0 {
		t.Fatalf("signalled %+v", s)
	}
	if rep.ConfirmedGone || len(rep.PIDs) != 2 {
		t.Fatalf("report %+v", rep)
	}
	for _, p := range rep.PIDs {
		if p.Gone || p.Note != inexactNote {
			t.Errorf("entry %+v", p)
		}
	}
}

// TestKillExesRestrictsRoots: with Exes set, only roots running the recorded browser binary are
// matched; their descendants are included whatever they run.
func TestKillExesRestrictsRoots(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	sys := newMemSys(
		Process{PID: 7000, PPID: 1, Start: 1, Exe: "/opt/chrome/chrome", Args: []string{"chrome", "--user-data-dir=" + dir}},
		Process{PID: 7001, PPID: 7000, Start: 2, Exe: "/opt/chrome/chrome_crashpad_handler", Args: []string{"crashpad"}},
		Process{PID: 7100, PPID: 1, Start: 3, Exe: "/usr/bin/python3", Args: []string{"python3", "--user-data-dir=" + dir}},
		Process{PID: 7101, PPID: 1, Start: 4, Args: []string{"/usr/bin/tool", "--user-data-dir=" + dir}},
	)
	sys.onSignal = func(pid int, _ syscall.Signal, procs map[int]Process) { delete(procs, pid) }
	o := withRoots(fastKill, testpath.Abs("/managed"))
	o.Exes = []string{"/opt/chrome/chrome"}
	rep, err := killByUserDataDir(context.Background(), sys, dir, o)
	if err != nil || !rep.ConfirmedGone {
		t.Fatalf("%v %s", err, rep.Summary())
	}
	got := map[int]bool{}
	for _, s := range sys.sent() {
		got[s.PID] = true
	}
	if !got[7000] || !got[7001] || got[7100] || got[7101] || len(got) != 2 {
		t.Fatalf("signalled %v, want 7000 and 7001 only", got)
	}

	// Without Exes, every exact match is a root (previous behaviour).
	sys2 := newMemSys(Process{PID: 7100, PPID: 1, Start: 3, Exe: "/usr/bin/python3", Args: []string{"python3", "--user-data-dir=" + dir}})
	sys2.onSignal = func(pid int, _ syscall.Signal, procs map[int]Process) { delete(procs, pid) }
	if _, err := killByUserDataDir(context.Background(), sys2, dir, withRoots(fastKill, testpath.Abs("/managed"))); err != nil || len(sys2.sent()) != 1 {
		t.Fatalf("no Exes: %v %+v", err, sys2.sent())
	}
}

func TestProcargsExe(t *testing.T) {
	b := []byte{2, 0, 0, 0}
	b = append(b, "/Applications/X.app/Contents/MacOS/X\x00\x00\x00x\x00--a\x00"...)
	if got := procargsExe(b); got != "/Applications/X.app/Contents/MacOS/X" {
		t.Fatalf("exe = %q", got)
	}
	if procargsExe([]byte{1}) != "" || procargsExe([]byte{1, 0, 0, 0, 0}) != "" {
		t.Fatal("short buffers")
	}
}
