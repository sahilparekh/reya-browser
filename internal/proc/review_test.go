package proc

// Review tests. Every process-level test here either uses an in-memory fake system (nothing is
// ever signalled for real) or the package's own fakechrome helper, and every file lives under
// t.TempDir().

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

// memSys is an in-memory process table. Signals are only recorded, never delivered to the OS.
// onList, when set, runs before each listing (with the 1-based listing number) and may mutate
// the table to simulate exits, pid reuse or argv rewrites.
type memSys struct {
	mu      sync.Mutex
	procs   map[int]Process
	lists   int
	signals []sentSignal
	onList  func(n int, procs map[int]Process)
	// onSignal may mutate the table after a signal is recorded (e.g. the process exits).
	onSignal func(pid int, sig syscall.Signal, procs map[int]Process)
}

type sentSignal struct {
	PID  int
	Sig  syscall.Signal
	Snap Process // the table entry at the moment of the signal
}

func newMemSys(ps ...Process) *memSys {
	m := &memSys{procs: map[int]Process{}}
	for _, p := range ps {
		if p.Cmdline == "" && p.Args != nil {
			p.Cmdline = joinArgs(p.Args)
		}
		m.procs[p.PID] = p
	}
	return m
}

func (m *memSys) list() ([]Process, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists++
	if m.onList != nil {
		m.onList(m.lists, m.procs)
	}
	out := make([]Process, 0, len(m.procs))
	for _, p := range m.procs {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.PID - b.PID })
	return out, nil
}

func (m *memSys) info(pid int) (Process, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.procs[pid]; ok {
		return p, nil
	}
	return Process{}, errNotFound
}

func (m *memSys) signal(pid int, _ uint64, sig syscall.Signal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.procs[pid]
	if !ok {
		return errNotFound
	}
	m.signals = append(m.signals, sentSignal{PID: pid, Sig: sig, Snap: p})
	if m.onSignal != nil {
		m.onSignal(pid, sig, m.procs)
	}
	return nil
}

func (m *memSys) sent() []sentSignal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.signals)
}

func proc(pid, ppid int, start uint64, args ...string) Process {
	return Process{PID: pid, PPID: ppid, Start: start, Args: args, Cmdline: joinArgs(args)}
}

var fastKill = KillOptions{TermGrace: 150 * time.Millisecond, KillGrace: 150 * time.Millisecond}

func withRoots(o KillOptions, roots ...string) KillOptions {
	o.Roots = roots
	return o
}

// TestReviewTrackedPIDReuseAdoptsStranger demonstrates a BUG (pid reuse safety).
//
// A tracked browser pid that exits and is reused by an unrelated program between the
// refresh() and discover() steps of wait() is fed back into discover() as a "root" (because the
// old target is not yet marked gone). track() then notices the identity changed, marks the old
// target gone, and adopts the NEW, unrelated process as a target. Its snapshot is the new
// process, so the pre-signal identity check passes and the stranger is signalled.
func TestReviewTrackedPIDReuseAdoptsStranger(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	browser := proc(5000, 4000, 100, "/chrome", "--user-data-dir="+dir)
	stranger := proc(5000, 1, 999, "/usr/bin/sshd", "-D")
	sys := newMemSys(browser)
	// Listing #1 is the initial discover. By listing #2 (inside wait, after a refresh that still
	// saw the browser alive) the browser has exited and its pid belongs to sshd.
	sys.onList = func(n int, procs map[int]Process) {
		if n == 2 {
			procs[5000] = stranger
		}
	}
	_, err := killByUserDataDir(context.Background(), sys, dir, withRoots(fastKill, testpath.Abs("/managed")))
	if err != nil {
		t.Fatal(err)
	}
	var toStranger []syscall.Signal
	for _, s := range sys.sent() {
		if s.Snap.Start == stranger.Start {
			toStranger = append(toStranger, s.Sig)
		}
	}
	if len(toStranger) > 0 {
		t.Errorf("BUG: unrelated process holding reused pid 5000 (%q) was signalled %d times (first: %v)",
			stranger.Cmdline, len(toStranger), toStranger[0])
	}
}

// TestReviewArgvRewriteSameInstance demonstrates a BUG (false confirmed_gone).
//
// A process whose start time is unchanged but whose argv changed (Chrome child processes rewrite
// their title with setproctitle on Linux, so /proc/<pid>/cmdline changes shortly after fork) is
// treated as "pid reused": it is marked gone and never signalled, so the report can claim
// confirmed_gone (and clear the profile's locks) while the process is still running.
func TestReviewArgvRewriteSameInstance(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	browser := proc(5000, 4000, 100, "/chrome", "--user-data-dir="+dir)
	child := proc(5001, 5000, 101, "/chrome", "--type=renderer", "--user-data-dir="+dir)
	sys := newMemSys(browser, child)
	// Signals end processes, like a real browser would.
	sys.onSignal = func(pid int, _ syscall.Signal, procs map[int]Process) { delete(procs, pid) }
	// Right after the first listing the child rewrites its title into one argv element: same
	// pid, same start time, different argv.
	rewritten := child
	rewritten.Args = []string{joinArgs(child.Args)}
	rewritten.Cmdline = rewritten.Args[0]
	sysWrap := &rewriteAfterFirstList{memSys: sys, rewritten: rewritten}

	rep, err := killByUserDataDir(context.Background(), sysWrap, dir, withRoots(fastKill, testpath.Abs("/managed")))
	if err != nil {
		t.Fatal(err)
	}
	_, alive := sys.procs[5001]
	if rep.ConfirmedGone && alive {
		t.Errorf("BUG: report says confirmed_gone but pid 5001 (same start time, rewritten argv) was never signalled and still runs: %+v", rep.PIDs)
	}
}

// rewriteAfterFirstList replaces pid 5001's entry with the rewritten one right after the first
// listing returns.
type rewriteAfterFirstList struct {
	*memSys
	rewritten Process
	once      sync.Once
}

func (r *rewriteAfterFirstList) list() ([]Process, error) {
	ps, err := r.memSys.list()
	r.once.Do(func() {
		r.memSys.mu.Lock()
		if _, ok := r.memSys.procs[5001]; ok {
			r.memSys.procs[5001] = r.rewritten
		}
		r.memSys.mu.Unlock()
	})
	return ps, err
}

// TestReviewProtectedPIDsNeverSignalled: processes that carry the target dir but are pid 1, this
// process, its parent, or an Exclude pid are never signalled, even as descendants of a match.
func TestReviewProtectedPIDsNeverSignalled(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	self, parent := os.Getpid(), os.Getppid()
	sys := newMemSys(
		proc(1, 0, 1, "/sbin/launchd", "--user-data-dir="+dir),
		proc(self, parent, 2, "/reya", "--user-data-dir="+dir),
		proc(parent, 1, 3, "/shell", "--user-data-dir="+dir),
		proc(7000, 1, 4, "/chrome", "--user-data-dir="+dir),
		proc(7001, 7000, 5, "/excluded"),
	)
	sys.onSignal = func(pid int, _ syscall.Signal, procs map[int]Process) { delete(procs, pid) }
	o := withRoots(fastKill, testpath.Abs("/managed"))
	o.Exclude = []int{7001}
	rep, err := killByUserDataDir(context.Background(), sys, dir, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sys.sent() {
		if s.PID != 7000 {
			t.Errorf("protected pid %d was signalled with %v", s.PID, s.Sig)
		}
	}
	if rep.ConfirmedGone {
		t.Errorf("protected processes are still alive, yet confirmed_gone: %+v", rep.PIDs)
	}
}

// TestReviewNeighborsInMemory covers matching rules without real processes: prefix neighbors,
// sub-directories, the dir inside another switch or argv[0], the space form, and dirs that only
// share a prefix are never signalled.
func TestReviewNeighborsInMemory(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	sys := newMemSys(
		proc(100, 1, 1, "/chrome", "--user-data-dir="+dir+"2"),
		proc(101, 1, 1, "/chrome", "--user-data-dir="+dir+"/sub"),
		proc(102, 1, 1, "/chrome", "--user-data-dir="+filepath.Dir(dir)),
		proc(103, 1, 1, "/chrome", "--profile="+dir),
		proc(104, 1, 1, "--user-data-dir="+dir),
		proc(105, 1, 1, "/chrome", "--user-data-dir", dir),
		proc(106, 1, 1, "/sh", "-c", "chrome --user-data-dir="+dir),
		proc(107, 1, 1, "/chrome", "--user-data-dir="+dir+" 2"),
		proc(108, 1, 1, "/chrome", "--user-data-dir="+dir+"/"), // same dir: must be killed
		proc(109, 1, 1, "/chrome", "--user-data-dir="+dir+"//"),
	)
	sys.onSignal = func(pid int, _ syscall.Signal, procs map[int]Process) { delete(procs, pid) }
	rep, err := killByUserDataDir(context.Background(), sys, dir, withRoots(fastKill, testpath.Abs("/managed")))
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, s := range sys.sent() {
		got = append(got, s.PID)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{108, 109}) {
		t.Errorf("signalled %v, want [108 109]", got)
	}
	if !rep.ConfirmedGone {
		t.Errorf("not confirmed gone: %s", rep.Summary())
	}
}

// TestReviewUnderRoots checks the managed-root guard on tricky spellings.
func TestReviewUnderRoots(t *testing.T) {
	cases := []struct {
		dir   string
		roots []string
		want  bool
	}{
		{"/r/ab/p", []string{"/r/ab"}, true},
		{"/r/ab/p/", []string{"/r/ab/"}, true},
		{"/r/abc/p", []string{"/r/ab"}, false}, // string prefix only
		{"/r/ab", []string{"/r/ab"}, false},    // the root itself
		{"/r/ab/../x", []string{"/r/ab"}, false},
		{"/r/ab/./p", []string{"/r/ab"}, true},
		{"/r/ab/..p", []string{"/r/ab"}, true}, // a name starting with ".." is still inside
		{"/x", []string{"", "relative"}, false},
		{"/", []string{"/r"}, false},
	}
	for _, c := range cases {
		c.dir = testpath.Abs(c.dir)
		for i := range c.roots {
			c.roots[i] = testpath.Abs(c.roots[i])
		}
		if got := underRoots(c.dir, c.roots); got != c.want {
			t.Errorf("underRoots(%q, %q) = %v, want %v", c.dir, c.roots, got, c.want)
		}
	}
	// Refusals happen before any listing.
	sys := newMemSys()
	for _, d := range []string{"", ".", "relative", testpath.Abs("/elsewhere/p")} {
		if _, err := killByUserDataDir(context.Background(), sys, d, withRoots(fastKill, testpath.Abs("/managed"))); err == nil {
			t.Errorf("dir %q accepted", d)
		}
	}
	if sys.lists != 0 {
		t.Errorf("refused requests listed processes %d times", sys.lists)
	}
}

// TestReviewRootDirMatchesNothing: with AllowForeign, "/" (and its spellings) never matches a
// process, so an operator mistake cannot kill everything started with a user-data-dir.
func TestReviewRootDirMatchesNothing(t *testing.T) {
	m := NewDirMatcher("/")
	for _, a := range []string{"--user-data-dir=/", "--user-data-dir=//", "--user-data-dir=/tmp", "--user-data-dir="} {
		if m.Match(Process{Args: []string{"chrome", a}}) {
			t.Errorf("dir / matched %q", a)
		}
	}
	if m.Match(Process{Cmdline: "chrome --user-data-dir=/ --x"}) {
		t.Error("dir / matched a ps command line")
	}
}

// TestReviewKillRealFakeSpellings kills a real fakechrome by alternative spellings of its dir:
// a trailing slash on the request and a path containing spaces, and checks an exact-prefix
// neighbor with a space survives.
func TestReviewKillRealFakeSpellings(t *testing.T) {
	root := t.TempDir()
	dir := profileDir(t, root, "my work")
	neighborDir := profileDir(t, root, "my work 2")
	target := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir, Children: 2})
	neighbor := fakechrome.Start(t, fakechrome.Options{UserDataDir: neighborDir})

	rep, err := KillByUserDataDir(context.Background(), dir+"/", KillOptions{Roots: []string{root}, TermGrace: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ConfirmedGone || len(rep.PIDs) != 3 {
		t.Fatalf("report: %s %+v", rep.Summary(), rep.PIDs)
	}
	if !target.Wait(3 * time.Second) {
		t.Error("target survived")
	}
	for _, p := range rep.PIDs {
		if p.PID == neighbor.PID {
			t.Errorf("neighbor %d in report", p.PID)
		}
	}
	if neighbor.Exited() || gone(t, neighbor.PID) {
		t.Error("neighbor with a space-suffixed dir was killed")
	}
}

// TestReviewKillContextCancel: a cancelled context stops the kill and returns its error without
// claiming the profile is gone.
func TestReviewKillContextCancel(t *testing.T) {
	dir := testpath.Abs("/managed/profiles/work")
	sys := newMemSys(proc(5000, 1, 100, "/chrome", "--user-data-dir="+dir))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	rep, err := killByUserDataDir(ctx, sys, dir, withRoots(KillOptions{TermGrace: time.Minute}, testpath.Abs("/managed")))
	if err == nil || rep.ConfirmedGone {
		t.Fatalf("err=%v confirmed=%v", err, rep.ConfirmedGone)
	}
}

// TestReviewLocksOnlyTouchesLockFiles: clearing a stale lock removes only the four lock names,
// never follows a symlinked companion out of the directory, and never recurses into a directory
// placed under a lock name.
func TestReviewLocksOnlyTouchesLockFiles(t *testing.T) {
	unixLocks(t)
	dir := t.TempDir()
	outside := t.TempDir()
	victimDir := filepath.Join(outside, "victimdir")
	if err := os.MkdirAll(filepath.Join(victimDir, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(outside, "victim")
	if err := os.WriteFile(victimFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	keep := []string{"Default", "Local State", "SingletonLockX", "SingletonLock.bak"}
	for _, n := range keep {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// SingletonSocket links to a directory outside, SingletonCookie to a file outside, and
	// RunningChromeVersion is a non-empty directory.
	permtest.Symlink(t, victimDir, filepath.Join(dir, SocketFileName))
	permtest.Symlink(t, victimFile, filepath.Join(dir, CookieFileName))
	must(t, os.MkdirAll(filepath.Join(dir, VersionFileName, "x"), 0o700))
	permtest.Symlink(t, hostname(t)+"-"+strconv.Itoa(deadPID(t)), filepath.Join(dir, LockFileName))

	res, err := ClearStaleLocks(dir, LockOptions{})
	if res.Status != LockCleared {
		t.Fatalf("status %q", res.Status)
	}
	if err == nil {
		t.Error("removing a non-empty directory under a lock name should be reported")
	}
	for _, p := range []string{victimFile, filepath.Join(victimDir, "inner"), filepath.Join(dir, VersionFileName, "x")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	for _, n := range keep {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("unrelated file %s removed", n)
		}
	}
	for _, n := range []string{LockFileName, SocketFileName, CookieFileName} {
		if _, err := os.Lstat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s still present", n)
		}
	}
}

// TestReviewLockHeldByLiveFakeViaSymlink: a live browser started through a symlinked spelling of
// the dir still holds its lock (no false "stale").
func TestReviewLockHeldByLiveFakeViaSymlink(t *testing.T) {
	unixLocks(t)
	real := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	permtest.Symlink(t, real, alias)
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: alias})
	permtest.Symlink(t, hostname(t)+"-"+strconv.Itoa(fc.PID), filepath.Join(real, LockFileName))
	res, err := ClearStaleLocks(real, LockOptions{})
	if err != nil || res.Status != LockHeld {
		t.Fatalf("got %+v %v, want held", res, err)
	}
	if _, err := os.Lstat(filepath.Join(real, LockFileName)); err != nil {
		t.Fatal("lock removed")
	}
}

// TestReviewLockUnknownArgvKept: a live lock owner whose argv cannot be read keeps the lock, and
// an info error other than "not found" keeps it too.
func TestReviewLockUnknownArgvKept(t *testing.T) {
	unixLocks(t)
	dir := t.TempDir()
	host := hostname(t)
	permtest.Symlink(t, host+"-4242", filepath.Join(dir, LockFileName))
	sys := newMemSys(Process{PID: 4242, PPID: 1, Start: 1}) // argv unreadable
	res, err := clearStaleLocks(sys, dir, LockOptions{}, func() (string, error) { return host, nil })
	if err != nil || res.Status != LockHeld {
		t.Fatalf("unreadable argv: %+v %v", res, err)
	}
	errSys := &errInfoSys{memSys: newMemSys()}
	res, err = clearStaleLocks(errSys, dir, LockOptions{}, func() (string, error) { return host, nil })
	if err != nil || res.Status != LockHeld {
		t.Fatalf("info error: %+v %v", res, err)
	}
}

type errInfoSys struct{ *memSys }

func (e *errInfoSys) info(int) (Process, error) { return Process{}, syscall.EPERM }

// TestReviewParsersNeverPanic feeds random and adversarial input to every parser.
func TestReviewParsersNeverPanic(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	inputs := [][]byte{nil, {}, {0}, []byte(")"), []byte("1 () "), []byte("-"), []byte("host-"), []byte("-1"),
		[]byte("h--5"), []byte("h-99999999999999999999"), []byte("  1  \n"), []byte("1 2"), []byte("x 2 y")}
	for range 2000 {
		b := make([]byte, r.IntN(64))
		for i := range b {
			const alphabet = "0123456789 ()-\x00\n\tabZ"
			b[i] = alphabet[r.IntN(len(alphabet))]
		}
		inputs = append(inputs, b)
	}
	// procargs2 with absurd argc values.
	for _, argc := range []uint32{0, 1, 1 << 31, 0xffffffff, 1000} {
		b := binary.NativeEndian.AppendUint32(nil, argc)
		inputs = append(inputs, append(b, "/x\x00\x00a\x00b"...))
	}
	for _, in := range inputs {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("panic on %q: %v", in, p)
				}
			}()
			_, _ = parseLock(string(in))
			_, _ = parsePS(in)
			_, _ = parseProcargs2(in)
			if l, err := parseLock(string(in)); err == nil && l.PID <= 0 {
				t.Errorf("parseLock(%q) accepted pid %d", in, l.PID)
			}
		}()
	}
}

// TestReviewRunRecordsHostile: hostile record files never panic, symlinked records are ignored,
// and liveProcess rejects records that would point at pid 0/1/negative.
func TestReviewRunRecordsHostile(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "x.json")
	must(t, os.WriteFile(outside, []byte(`{"session":"evil","pid":5,"user_data_dir":"/"}`), 0o600))
	permtest.Symlink(t, outside, filepath.Join(dir, "link.json"))
	for name, body := range map[string]string{
		"a.json": `{"pid":"x"}`,
		"b.json": `[]`,
		"c.json": `null`,
		"d.json": `{"pid":-1,"user_data_dir":"/p"}`,
		"e.json": `{"pid":1e100}`,
		"f.json": "\x00\xff",
	} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	recs, _ := ReadRunRecords(dir)
	for _, r := range recs {
		if r.Session == "evil" {
			t.Error("symlinked record was read")
		}
		if _, ok := liveProcess(newMemSys(Process{PID: r.PID, Args: []string{"x", "--user-data-dir=" + r.UserDataDir}}), r); ok && r.PID <= 1 {
			t.Errorf("record with pid %d treated as live", r.PID)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// deadPID returns the pid of a process that has already exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	p, err := os.StartProcess("/bin/sh", []string{"sh", "-c", "exit 0"}, &os.ProcAttr{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	return p.Pid
}
