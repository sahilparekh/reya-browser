package proc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// Default grace periods for KillByUserDataDir.
const (
	DefaultTermGrace = 3 * time.Second
	DefaultKillGrace = 2 * time.Second
)

const (
	pollInterval = 50 * time.Millisecond
	quietPasses  = 3  // consecutive empty re-lists needed to call the profile gone
	maxPasses    = 40 // bound on the final re-list loop
)

// KillOptions configures KillByUserDataDir.
type KillOptions struct {
	// Roots are the directories Reya Browser manages (profiles, ephemeral dirs). The user-data-dir
	// must lie strictly inside one of them unless AllowForeign is set.
	Roots []string
	// AllowForeign permits a user-data-dir outside Roots (operator-only, e.g. `profile kill --foreign`).
	AllowForeign bool
	// TermGrace is how long to wait after SIGTERM before escalating to SIGKILL. 0 means DefaultTermGrace.
	TermGrace time.Duration
	// KillGrace is how long to wait after SIGKILL for processes to disappear. 0 means DefaultKillGrace.
	KillGrace time.Duration
	// ClearLocks removes Chrome's Singleton* lock files once every process is confirmed gone.
	ClearLocks bool
	// Exclude lists extra pids that must never be signalled (pid 0, pid 1, this process and its
	// parent are always excluded).
	Exclude []int
	// Exes, when set, restricts root matches to processes running one of these executables
	// (absolute paths, normally the recorded browser binary). Descendants of a matched root are
	// still included whatever they run. Empty means any executable.
	Exes []string
}

// EndedBy says how a process ended.
type EndedBy string

// EndedBy values.
const (
	// EndedByBrowser means the process exited before we signalled it (usually because the browser
	// process it belonged to exited).
	EndedByBrowser EndedBy = "browser"
	// EndedBySIGTERM means it exited after SIGTERM.
	EndedBySIGTERM EndedBy = "SIGTERM"
	// EndedBySIGKILL means it exited after SIGKILL.
	EndedBySIGKILL EndedBy = "SIGKILL"
)

// KilledProcess is one process handled by KillByUserDataDir.
type KilledProcess struct {
	PID     int     `json:"pid"`
	EndedBy EndedBy `json:"ended_by,omitempty"` // empty while the process is still alive
	Gone    bool    `json:"gone"`
	// Exiting says a process not gone has stopped but is still finishing its termination (on
	// Windows: its exit code is set, its handle not yet signalled). It runs nothing any more, but
	// may still hold files of the profile until the kernel has finished tearing it down.
	Exiting bool   `json:"exiting,omitempty"`
	Note    string `json:"note,omitempty"` // e.g. pid reused, permission denied, protected pid
}

// Report is the result of KillByUserDataDir.
type Report struct {
	UserDataDir   string          `json:"user_data_dir"`
	PIDs          []KilledProcess `json:"pids"`
	ConfirmedGone bool            `json:"confirmed_gone"`
	LocksCleared  []string        `json:"locks_cleared"`
}

// OnlyExiting reports whether the report is not confirmed gone only because some processes were
// still finishing their termination: at least one process is not gone, and every one that is not
// gone is Exiting.
func (r Report) OnlyExiting() bool {
	n := 0
	for _, p := range r.PIDs {
		if p.Gone {
			continue
		}
		if !p.Exiting {
			return false
		}
		n++
	}
	return n > 0
}

// Summary renders the report as one human-readable line.
func (r Report) Summary() string {
	var byTerm, byKill int
	for _, p := range r.PIDs {
		switch p.EndedBy {
		case EndedBySIGTERM:
			byTerm++
		case EndedBySIGKILL:
			byKill++
		}
	}
	var b strings.Builder
	if len(r.PIDs) == 0 {
		b.WriteString("no process found")
	} else {
		fmt.Fprintf(&b, "%d process(es) ended", len(r.PIDs))
		var parts []string
		if byTerm > 0 {
			parts = append(parts, fmt.Sprintf("%d by SIGTERM", byTerm))
		}
		if byKill > 0 {
			parts = append(parts, fmt.Sprintf("%d by SIGKILL", byKill))
		}
		if len(parts) > 0 {
			b.WriteString(" (" + strings.Join(parts, ", ") + ")")
		}
	}
	if r.ConfirmedGone {
		b.WriteString(" — confirmed gone")
	} else {
		var alive, exiting []string
		for _, p := range r.PIDs {
			switch {
			case p.Gone:
			case p.Exiting:
				exiting = append(exiting, fmt.Sprint(p.PID))
			default:
				alive = append(alive, fmt.Sprint(p.PID))
			}
		}
		b.WriteString(" — NOT confirmed gone")
		if len(alive) > 0 {
			b.WriteString(", still alive: " + strings.Join(alive, ", "))
		}
		if len(exiting) > 0 {
			b.WriteString(", still finishing their termination: " + strings.Join(exiting, ", "))
		}
	}
	if len(r.LocksCleared) > 0 {
		b.WriteString("; lock files removed: " + strings.Join(r.LocksCleared, ", "))
	}
	return b.String()
}

// KillByUserDataDir ends every process started with --user-data-dir=dir, plus all their
// descendants: SIGTERM, wait TermGrace, SIGKILL, wait KillGrace, then re-list until three quiet
// passes in a row find nothing. Each pid is re-checked against the identity recorded when it was
// found (start time and command line) right before every signal, so a reused pid is never
// signalled. With opts.ClearLocks, Chrome's lock files are removed only when every process is
// confirmed gone. A process that has stopped but is still finishing its termination
// (Process.Exiting, Windows only) is neither signalled nor waited for: it is reported with
// Exiting set and keeps the report from being confirmed gone (see Report.OnlyExiting).
//
// The error is non-nil only when the request is refused (bad or foreign dir), the process table
// cannot be read, or ctx ends; check Report.ConfirmedGone for the outcome of the kill itself.
func KillByUserDataDir(ctx context.Context, dir string, opts KillOptions) (Report, error) {
	return killByUserDataDir(ctx, osSys{}, dir, opts)
}

type target struct {
	snap Process
	sent EndedBy // last signal successfully sent
	gone bool
	// exiting says the process was last seen stopped but still finishing its termination
	// (Process.Exiting): it is not signalled again and not waited for, but it is not gone.
	exiting bool
	note    string
}

type killer struct {
	ctx       context.Context // bounds every listing and the matching of what it found
	sys       system
	m         DirMatcher
	exes      []string
	targets   []*target
	current   map[int]*target // pid → instance we track
	protected map[int]bool
	inexact   bool // some match came from a joined command line only
}

// exitingNote marks a target that has stopped but is still finishing its termination.
const exitingNote = "exit code set, termination not finished"

// inexactNote marks targets known only from a joined command line.
const inexactNote = "listing is not exact (command line only, no argv); matched but not signalled"

func killByUserDataDir(ctx context.Context, sys system, dir string, opts KillOptions) (Report, error) {
	rep := Report{UserDataDir: dir, PIDs: []KilledProcess{}, LocksCleared: []string{}}
	if dir == "" || !filepath.IsAbs(dir) {
		return rep, action.New(CodeBadDir, fmt.Sprintf("user-data-dir %q is not an absolute path", dir),
			"Pass the absolute path of the profile's user-data directory.")
	}
	if !opts.AllowForeign && !underRoots(dir, opts.Roots) {
		return rep, action.New(CodeForeignDir,
			fmt.Sprintf("%s is not a Reya Browser profile directory", dir),
			"Only browsers of managed profiles can be killed. An operator can override this for a foreign directory.")
	}
	termGrace := cmp.Or(opts.TermGrace, DefaultTermGrace)
	killGrace := cmp.Or(opts.KillGrace, DefaultKillGrace)

	k := &killer{ctx: ctx, sys: sys, m: NewDirMatcher(dir), exes: opts.Exes, current: map[int]*target{}, protected: map[int]bool{
		0: true, 1: true, os.Getpid(): true, os.Getppid(): true,
	}}
	for _, p := range opts.Exclude {
		k.protected[p] = true
	}

	if _, err := k.discover(); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return rep, err
		}
		return rep, action.Wrap(err, CodeListFailed, "could not list processes: "+err.Error(), "")
	}
	err := k.run(ctx, termGrace, killGrace)

	confirmed := err == nil
	for _, t := range k.targets {
		kp := KilledProcess{PID: t.snap.PID, Gone: t.gone, Note: t.note}
		switch {
		case t.gone:
			kp.EndedBy = cmp.Or(t.sent, EndedByBrowser)
		case t.exiting:
			kp.EndedBy = cmp.Or(t.sent, EndedByBrowser)
			kp.Exiting = true
			kp.Note = cmp.Or(kp.Note, exitingNote)
			confirmed = false
		default:
			confirmed = false
		}
		rep.PIDs = append(rep.PIDs, kp)
	}
	rep.ConfirmedGone = confirmed
	if err != nil {
		return rep, err
	}
	if k.inexact {
		return rep, action.New(CodeInexactListing,
			"the process list had no exact argv for some matching processes, so they were reported but not signalled",
			"The system process table could not be read exactly. Stop the listed pids by hand, or retry.")
	}
	if confirmed && opts.ClearLocks {
		res, lerr := clearStaleLocks(sys, dir, LockOptions{}, os.Hostname)
		rep.LocksCleared = append(rep.LocksCleared, res.Removed...)
		if lerr != nil {
			return rep, fmt.Errorf("clear locks: %w", lerr)
		}
	}
	return rep, nil
}

// run drives the TERM → KILL → quiet-pass sequence.
func (k *killer) run(ctx context.Context, termGrace, killGrace time.Duration) error {
	k.signalLive(syscall.SIGTERM, EndedBySIGTERM)
	if err := k.wait(ctx, termGrace, syscall.SIGTERM, EndedBySIGTERM); err != nil {
		return err
	}
	k.signalLive(syscall.SIGKILL, EndedBySIGKILL)
	if err := k.wait(ctx, killGrace, syscall.SIGKILL, EndedBySIGKILL); err != nil {
		return err
	}
	// Re-list until quietPasses consecutive passes find nothing alive. Anything that shows up
	// (a late child, a process that survived) is killed outright.
	quiet := 0
	for pass := 0; quiet < quietPasses && pass < maxPasses; pass++ {
		if pass > 0 {
			if err := sleep(ctx, pollInterval); err != nil {
				return err
			}
		}
		live, err := k.discover()
		if err != nil {
			return err
		}
		if live == 0 {
			quiet++
			continue
		}
		quiet = 0
		k.signalLive(syscall.SIGKILL, EndedBySIGKILL)
	}
	return nil
}

// wait polls until every target is gone or grace elapses. Newly discovered processes of the
// profile receive sig as soon as they are seen.
func (k *killer) wait(ctx context.Context, grace time.Duration, sig syscall.Signal, as EndedBy) error {
	deadline := time.Now().Add(grace)
	for {
		if k.refresh() == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return nil
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
		if _, err := k.discover(); err == nil {
			k.signalUnsignalled(sig, as)
		}
	}
}

// discover lists processes, adds new matches and their descendants as targets, and returns how
// many tracked targets are alive afterwards.
//
// Only two kinds of process are ever adopted: one that itself carries the user-data-dir (and runs
// an allowed executable), and one whose parent is such a process or a tracked target that is
// still the same instance. A pid we tracked earlier is never adopted again just because it is
// the same number: if it now belongs to another program, it stays out.
func (k *killer) discover() (int, error) {
	procs, err := k.list()
	if err != nil {
		return 0, err
	}
	trusted := map[int]bool{}
	var roots []int
	for _, p := range procs {
		// Matching can touch the file system (resolving another process's directory spelling):
		// a sweep whose time is up stops here rather than after the whole table.
		if err := k.ctx.Err(); err != nil {
			return 0, err
		}
		if p.Zombie || !k.m.Match(p) || (len(k.exes) > 0 && !exeMatches(p, k.exes)) {
			continue
		}
		k.track(p)
		trusted[p.PID] = true
		roots = append(roots, p.PID)
	}
	byPID := make(map[int]Process, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	// Tracked targets that are still the same instance can have children forked since the first
	// listing.
	for pid, t := range k.current {
		if trusted[pid] || t.gone {
			continue
		}
		if p, ok := byPID[pid]; ok && !p.Zombie && sameInstance(t.snap, p) {
			trusted[pid] = true
			roots = append(roots, pid)
		}
	}
	// Descendants come breadth-first, so a parent is decided before its children.
	for _, d := range Descendants(procs, roots...) {
		if d.Zombie || !trusted[d.PPID] {
			continue
		}
		k.track(d)
		trusted[d.PID] = true
	}
	return k.refresh(), nil
}

// list lists the processes, but returns when ctx ends even if the listing has not: the system
// can be slow to answer for some process (on Windows, one being torn down on a loaded machine),
// and a sweep must not outlive the time it was given. A listing left behind finishes on its own.
func (k *killer) list() ([]Process, error) {
	if err := k.ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		procs []Process
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		ps, err := k.sys.list()
		ch <- result{ps, err}
	}()
	select {
	case r := <-ch:
		return r.procs, r.err
	case <-k.ctx.Done():
		return nil, k.ctx.Err()
	}
}

// track records p as a target. The caller has established that p belongs to the profile.
func (k *killer) track(p Process) {
	if t, ok := k.current[p.PID]; ok {
		if sameInstance(t.snap, p) {
			return
		}
		// Same pid, different instance: the one we tracked is gone.
		t.gone = true
	}
	t := &target{snap: p}
	switch {
	case k.protected[p.PID]:
		t.note = "protected pid; never signalled"
	case p.Args == nil:
		t.note = inexactNote
		k.inexact = true
	}
	k.targets = append(k.targets, t)
	k.current[p.PID] = t
}

// refresh updates the gone flag of every target and returns the number still alive. A process
// still finishing its termination is not alive: nothing more can be done to it, so it is not
// waited for here (it is reported, and the profile is not confirmed free).
func (k *killer) refresh() int {
	live := 0
	for _, t := range k.targets {
		if t.gone {
			continue
		}
		cur, err := k.sys.info(t.snap.PID)
		switch {
		case IsNotFound(err), err == nil && cur.Zombie:
			t.gone = true
		case err == nil && !sameInstance(t.snap, cur):
			t.gone = true
			if t.note == "" {
				t.note = "pid now belongs to another process"
			}
		case err == nil && cur.Exiting:
			t.exiting = true
		default:
			t.exiting = false
			live++
		}
	}
	return live
}

func (k *killer) signalLive(sig syscall.Signal, as EndedBy) {
	for _, t := range k.targets {
		if !t.gone && !t.exiting {
			k.send(t, sig, as)
		}
	}
}

func (k *killer) signalUnsignalled(sig syscall.Signal, as EndedBy) {
	for _, t := range k.targets {
		if !t.gone && !t.exiting && t.sent == "" {
			k.send(t, sig, as)
		}
	}
}

// send re-checks the pid's identity and only then signals it.
func (k *killer) send(t *target, sig syscall.Signal, as EndedBy) {
	pid := t.snap.PID
	if pid <= 1 || k.protected[pid] {
		return
	}
	if t.snap.Args == nil {
		// Without exact argv, a dir containing spaces cannot be told apart from a neighbour, so
		// a command-line-only match is reported but never signalled.
		t.note = inexactNote
		k.inexact = true
		return
	}
	cur, err := k.sys.info(pid)
	switch {
	case IsNotFound(err), err == nil && cur.Zombie:
		t.gone = true
		return
	case err != nil:
		t.note = "could not re-check pid before signalling: " + err.Error()
		return
	case !sameInstance(t.snap, cur):
		// The pid was reused between listing and now: the process we found is gone, and the
		// one holding the pid is not ours to signal.
		t.gone = true
		t.note = "pid reused by another process; not signalled"
		return
	case cur.Exiting:
		t.exiting = true // already terminating: a signal changes nothing
		return
	}
	switch err := k.sys.signal(pid, t.snap.Start, sig); {
	case err == nil:
		t.sent = as
	case IsNotFound(err):
		t.gone = true
	default:
		t.note = fmt.Sprintf("%s failed: %v", as, err)
	}
}

// underRoots reports whether dir lies strictly inside one of roots, comparing both the cleaned
// and the symlink-resolved spellings.
func underRoots(dir string, roots []string) bool {
	dirs := spellings(dir)
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		for _, rs := range spellings(r) {
			for _, d := range dirs {
				rel, err := filepath.Rel(rs, d)
				if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	return false
}

// spellings returns p cleaned and, unless Windows would send it to a share or device (p may come
// from another process's command line), resolved.
func spellings(p string) []string {
	out := []string{filepath.Clean(p)}
	if winpath.Guard(p) != nil {
		return out
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != out[0] {
		out = append(out, real)
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
