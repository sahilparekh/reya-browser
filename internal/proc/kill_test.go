package proc

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func findPID(t *testing.T, rep Report, pid int) KilledProcess {
	t.Helper()
	for _, p := range rep.PIDs {
		if p.PID == pid {
			return p
		}
	}
	t.Fatalf("pid %d not in report %+v", pid, rep)
	return KilledProcess{}
}

// TestKillProfileAndChild: a fake browser with a child process is killed with its
// child, the report says confirmed_gone, and the stale lock is cleared afterwards.
func TestKillProfileAndChild(t *testing.T) {
	unixLocks(t)
	root := t.TempDir()
	dir := profileDir(t, root, "work")
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir, Children: 1})
	if len(fc.ChildPIDs) != 1 {
		t.Fatalf("want 1 child, got %v", fc.ChildPIDs)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	permtest.Symlink(t, host+"-"+strconv.Itoa(fc.PID), filepath.Join(dir, LockFileName))
	permtest.Symlink(t, "/nonexistent/socket", filepath.Join(dir, SocketFileName))

	rep, err := KillByUserDataDir(context.Background(), dir, KillOptions{Roots: []string{root}, ClearLocks: true})
	if err != nil {
		t.Fatalf("KillByUserDataDir: %v (report %+v)", err, rep)
	}
	if !rep.ConfirmedGone {
		t.Fatalf("not confirmed gone: %s", rep.Summary())
	}
	if len(rep.PIDs) != 2 {
		t.Fatalf("want 2 pids in report, got %+v", rep.PIDs)
	}
	if got := findPID(t, rep, fc.PID); !got.Gone || got.EndedBy != EndedBySIGTERM {
		t.Errorf("browser entry = %+v, want gone by SIGTERM", got)
	}
	if got := findPID(t, rep, fc.ChildPIDs[0]); !got.Gone || (got.EndedBy != EndedBySIGTERM && got.EndedBy != EndedByBrowser) {
		t.Errorf("child entry = %+v, want gone", got)
	}
	if !fc.Wait(2 * time.Second) {
		t.Error("fake browser still running")
	}
	for _, pid := range append([]int{fc.PID}, fc.ChildPIDs...) {
		if !gone(t, pid) {
			t.Errorf("pid %d still alive", pid)
		}
	}
	if !slices.Contains(rep.LocksCleared, LockFileName) || !slices.Contains(rep.LocksCleared, SocketFileName) {
		t.Errorf("locks cleared = %v", rep.LocksCleared)
	}
	if _, err := os.Lstat(filepath.Join(dir, LockFileName)); !os.IsNotExist(err) {
		t.Errorf("SingletonLock still present: %v", err)
	}
	t.Log(rep.Summary())
}

// TestKillEscalatesToSIGKILL: a fake that ignores SIGTERM ends by SIGKILL.
func TestKillEscalatesToSIGKILL(t *testing.T) {
	noSignals(t)
	root := t.TempDir()
	dir := profileDir(t, root, "stubborn")
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir, IgnoreTERM: true, Children: 1, ChildIgnoreTERM: true})

	start := time.Now()
	rep, err := KillByUserDataDir(context.Background(), dir, KillOptions{Roots: []string{root}, TermGrace: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ConfirmedGone {
		t.Fatalf("not confirmed gone: %s", rep.Summary())
	}
	if got := findPID(t, rep, fc.PID); got.EndedBy != EndedBySIGKILL {
		t.Errorf("browser ended_by = %q, want SIGKILL", got.EndedBy)
	}
	if time.Since(start) < 300*time.Millisecond {
		t.Error("SIGKILL sent before the TERM grace period")
	}
	for _, pid := range append([]int{fc.PID}, fc.ChildPIDs...) {
		if !gone(t, pid) {
			t.Errorf("pid %d still alive", pid)
		}
	}
}

// TestKillLeavesPrefixNeighbor: killing "work" leaves a browser on "work2" alone,
// while spellings of the same dir (trailing slash, symlink-resolved path) are matched.
func TestKillLeavesPrefixNeighbor(t *testing.T) {
	root := t.TempDir()
	work := profileDir(t, root, "work")
	work2 := profileDir(t, root, "work2")
	alias := filepath.Join(root, "alias")
	permtest.Symlink(t, work, alias)
	real, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}

	neighbor := fakechrome.Start(t, fakechrome.Options{UserDataDir: work2})
	slash := fakechrome.Start(t, fakechrome.Options{UserDataDir: work + "/"})
	resolved := fakechrome.Start(t, fakechrome.Options{UserDataDir: real})
	other := fakechrome.Start(t, fakechrome.Options{Args: []string{"--profile=" + work}}) // dir in another switch

	rep, err := KillByUserDataDir(context.Background(), alias, KillOptions{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ConfirmedGone {
		t.Fatalf("not confirmed gone: %s", rep.Summary())
	}
	if !slash.Wait(2*time.Second) || !resolved.Wait(2*time.Second) {
		t.Fatal("browsers on the target dir survived")
	}
	for _, p := range rep.PIDs {
		if p.PID == neighbor.PID || p.PID == other.PID {
			t.Errorf("unrelated pid %d appears in report", p.PID)
		}
	}
	if neighbor.Exited() || gone(t, neighbor.PID) {
		t.Error("neighbor on work2 was killed")
	}
	if other.Exited() || gone(t, other.PID) {
		t.Error("process mentioning the dir in another switch was killed")
	}
}

// reuseSys simulates pid reuse: after the first listing, info() reports a different process
// instance for one pid, and every signal is recorded instead of sent for that pid.
type reuseSys struct {
	osSys
	pid int

	mu       sync.Mutex
	signals  map[int][]syscall.Signal
	listings int
}

func (s *reuseSys) list() ([]Process, error) {
	s.mu.Lock()
	s.listings++
	s.mu.Unlock()
	return s.osSys.list()
}

func (s *reuseSys) info(pid int) (Process, error) {
	p, err := s.osSys.info(pid)
	if err == nil && pid == s.pid {
		// Same pid, but now another program started later.
		p.Start += 12345
		p.Args = []string{"/usr/bin/unrelated", "--serve"}
		p.Cmdline = joinArgs(p.Args)
	}
	return p, err
}

func (s *reuseSys) signal(pid int, start uint64, sig syscall.Signal) error {
	s.mu.Lock()
	if s.signals == nil {
		s.signals = map[int][]syscall.Signal{}
	}
	s.signals[pid] = append(s.signals[pid], sig)
	s.mu.Unlock()
	if pid == s.pid {
		return nil // never deliver to the "reused" pid
	}
	return s.osSys.signal(pid, start, sig)
}

// exitingSys reports one pid as stopped but still finishing its termination (as Windows does for
// a process whose exit code is set and whose handle is not signalled yet), and records the
// signals sent to it instead of delivering them.
type exitingSys struct {
	osSys
	pid int

	mu      sync.Mutex
	signals []syscall.Signal
}

func (s *exitingSys) mark(p Process) Process {
	if p.PID == s.pid {
		p.Exiting = true
	}
	return p
}

func (s *exitingSys) list() ([]Process, error) {
	ps, err := s.osSys.list()
	for i := range ps {
		ps[i] = s.mark(ps[i])
	}
	return ps, err
}

func (s *exitingSys) info(pid int) (Process, error) {
	p, err := s.osSys.info(pid)
	return s.mark(p), err
}

func (s *exitingSys) signal(pid int, start uint64, sig syscall.Signal) error {
	if pid == s.pid {
		s.mu.Lock()
		s.signals = append(s.signals, sig)
		s.mu.Unlock()
		return nil
	}
	return s.osSys.signal(pid, start, sig)
}

// A process that has stopped but is still finishing its termination is not signalled and not
// waited for: the sweep returns promptly, reports it as exiting (not gone, so the profile is not
// confirmed free and no lock is cleared), and OnlyExiting says that is all that is left.
func TestKillReportsAProcessStillFinishingItsTermination(t *testing.T) {
	root := t.TempDir()
	dir := profileDir(t, root, "exiting")
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir})

	sys := &exitingSys{pid: fc.PID}
	start := time.Now()
	rep, err := killByUserDataDir(context.Background(), sys, dir, KillOptions{Roots: []string{root}, ClearLocks: true})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	sys.mu.Lock()
	sent := slices.Clone(sys.signals)
	sys.mu.Unlock()
	if len(sent) != 0 {
		t.Errorf("a process finishing its termination was signalled: %v", sent)
	}
	got := findPID(t, rep, fc.PID)
	if got.Gone || !got.Exiting || got.Note == "" {
		t.Errorf("report entry = %+v, want not gone, exiting, with a note", got)
	}
	if rep.ConfirmedGone || !rep.OnlyExiting() || len(rep.LocksCleared) != 0 {
		t.Errorf("report = %+v, want not confirmed gone, only exiting, no lock cleared", rep)
	}
	// The default grace periods are 3 s and 2 s; a process finishing its termination is waited
	// for by neither.
	if took > 3*time.Second {
		t.Errorf("the sweep took %s", took)
	}
	t.Log(rep.Summary())
}

// OnlyExiting is true only when something is left and all of it is finishing its termination.
func TestReportOnlyExiting(t *testing.T) {
	cases := []struct {
		pids []KilledProcess
		want bool
	}{
		{nil, false},
		{[]KilledProcess{{PID: 1, Gone: true}}, false},
		{[]KilledProcess{{PID: 1, Gone: true}, {PID: 2, Exiting: true}}, true},
		{[]KilledProcess{{PID: 2, Exiting: true}, {PID: 3}}, false},
	}
	for _, c := range cases {
		if got := (Report{PIDs: c.pids}).OnlyExiting(); got != c.want {
			t.Errorf("OnlyExiting(%+v) = %v, want %v", c.pids, got, c.want)
		}
	}
}

// TestKillSkipsReusedPID: when a pid's identity changes between listing and
// signalling (pid reuse), that pid is not signalled.
func TestKillSkipsReusedPID(t *testing.T) {
	root := t.TempDir()
	dir := profileDir(t, root, "reuse")
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir})

	sys := &reuseSys{pid: fc.PID}
	rep, err := killByUserDataDir(context.Background(), sys, dir, KillOptions{Roots: []string{root}, TermGrace: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	sys.mu.Lock()
	sent := sys.signals[fc.PID]
	sys.mu.Unlock()
	if len(sent) != 0 {
		t.Fatalf("reused pid was signalled: %v", sent)
	}
	got := findPID(t, rep, fc.PID)
	if got.EndedBy == EndedBySIGTERM || got.EndedBy == EndedBySIGKILL || got.Note == "" {
		t.Errorf("report entry = %+v, want not signalled with a note", got)
	}
	if fc.Exited() || gone(t, fc.PID) {
		t.Error("the process holding the pid was killed")
	}
}

// TestKillRefusesForeignDir checks that dirs outside the managed roots (and relative dirs) are
// refused unless AllowForeign is set, and that nothing is signalled.
func TestKillRefusesForeignDir(t *testing.T) {
	root := t.TempDir()
	foreign := t.TempDir()
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: foreign})

	for _, tc := range []struct {
		dir  string
		code action.Code
	}{
		{foreign, CodeForeignDir},
		{root, CodeForeignDir}, // the root itself is not a profile
		{root + "/../" + filepath.Base(foreign), CodeForeignDir},
		{"relative/work", CodeBadDir},
		{"", CodeBadDir},
	} {
		_, err := KillByUserDataDir(context.Background(), tc.dir, KillOptions{Roots: []string{root}})
		if got := action.CodeOf(err); got != tc.code {
			t.Errorf("dir %q: code %q, want %q (err %v)", tc.dir, got, tc.code, err)
		}
	}
	if fc.Exited() || gone(t, fc.PID) {
		t.Fatal("a refused kill signalled the process")
	}
	rep, err := KillByUserDataDir(context.Background(), foreign, KillOptions{AllowForeign: true})
	if err != nil || !rep.ConfirmedGone {
		t.Fatalf("AllowForeign kill: %v %s", err, rep.Summary())
	}
}

// TestKillNothingRunning: a profile without processes reports confirmed_gone with no pids.
func TestKillNothingRunning(t *testing.T) {
	root := t.TempDir()
	dir := profileDir(t, root, "idle")
	rep, err := KillByUserDataDir(context.Background(), dir, KillOptions{Roots: []string{root}})
	if err != nil || !rep.ConfirmedGone || len(rep.PIDs) != 0 {
		t.Fatalf("got %+v, %v", rep, err)
	}
	if s := rep.Summary(); s != "no process found — confirmed gone" {
		t.Errorf("summary = %q", s)
	}
}
