package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// SweepOptions configures SweepOrphans.
type SweepOptions struct {
	// RunDir is the daemon's run directory (records under RunDir/browsers).
	RunDir string
	// Roots are the directories whose profiles this daemon manages. Only
	// browsers whose --user-data-dir lies inside one of them are ever
	// signalled.
	Roots []string
	// Self is the running daemon's pid (0 means this process). Its own
	// records and its descendants are never touched.
	Self int
	// Bus receives a browser.exited event (reason orphan_reaped) for each
	// browser ended.
	Bus events.Bus
	// TermGrace and KillGrace tune the kill (proc defaults if 0).
	TermGrace, KillGrace time.Duration
	Logger               *slog.Logger
	// Spare lists --user-data-dir directories in use by a live process
	// (for example one whose profile lock is held) that has no record in
	// RunDir. Browsers on them are never signalled, and a record naming one
	// is kept for a later sweep.
	Spare []string
}

// Reaped describes one browser SweepOrphans dealt with.
type Reaped struct {
	// Session is the record's session, or "" for a browser found without a
	// record.
	Session     string      `json:"session,omitempty"`
	PID         int         `json:"pid,omitempty"`
	UserDataDir string      `json:"user_data_dir"`
	Report      proc.Report `json:"report"`
	Err         string      `json:"error,omitempty"`
}

// SweepResult is what SweepOrphans did.
type SweepResult struct {
	// Reaped lists browsers that were still running and were ended (or that
	// could not be confirmed gone; see Err).
	Reaped []Reaped `json:"reaped"`
	// StaleRecords lists sessions whose record was removed because its
	// browser was already gone.
	StaleRecords []string `json:"stale_records"`
}

// SweepOrphans ends browsers that a previous daemon started and left
// behind. Run it once when the daemon starts, before any session.
//
// It reads the run records: a record whose daemon is gone and whose browser
// still runs (same pid, start time and profile) has that browser and its
// helpers ended; records whose browser is already gone are removed. Then it
// looks for strays, browsers without a record whose --user-data-dir lies
// inside Roots, which are not this daemon's and not in a profile of a live
// daemon's record, and ends them too.
//
// Records of a daemon that is still running are left alone, as are records
// of browsers the daemon attached to rather than started. Roots that are too
// wide (see launcher.CheckManagedRoot) make it refuse to run.
func SweepOrphans(ctx context.Context, o SweepOptions) (SweepResult, error) {
	res := SweepResult{Reaped: []Reaped{}, StaleRecords: []string{}}
	// A root that is or contains the home directory or a default browser
	// directory would reach other applications' processes (their helpers
	// carry --user-data-dir too): refuse the whole sweep.
	for _, r := range o.Roots {
		if err := launcher.CheckManagedRoot(r); err != nil {
			return res, err
		}
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	self := o.Self
	if self == 0 {
		self = os.Getpid()
	}
	var errs []error
	var dir string
	var recs []proc.RunRecord
	if o.RunDir != "" {
		dir = filepath.Join(o.RunDir, proc.RunRecordSubdir)
		var err error
		recs, err = proc.ReadRunRecords(dir)
		if err != nil {
			errs = append(errs, err)
		}
	}
	// Profiles a live daemon still owns: never touched by the stray pass.
	var busy []proc.DirMatcher
	spare := make([]proc.DirMatcher, 0, len(o.Spare))
	for _, d := range o.Spare {
		spare = append(spare, proc.NewDirMatcher(d))
	}
	busy = append(busy, spare...)
	for _, r := range recs {
		if r.DaemonPID == self || daemonAlive(r.DaemonPID) {
			busy = append(busy, proc.NewDirMatcher(r.UserDataDir))
			continue
		}
		if slices.ContainsFunc(spare, func(m proc.DirMatcher) bool { return m.MatchArg("--user-data-dir=" + r.UserDataDir) }) {
			continue
		}
		if !r.Owned {
			removeRecord(dir, r.Session, log)
			continue
		}
		p, live := proc.LiveProcess(r)
		if !live {
			removeRecord(dir, r.Session, log)
			res.StaleRecords = append(res.StaleRecords, r.Session)
			continue
		}
		var exes []string
		if r.Exe != "" {
			exes = []string{r.Exe}
		}
		rep, err := proc.KillByUserDataDir(ctx, r.UserDataDir, proc.KillOptions{
			Roots: o.Roots, Exes: exes, ClearLocks: true, TermGrace: o.TermGrace, KillGrace: o.KillGrace,
			Exclude: []int{self},
		})
		rr := Reaped{Session: r.Session, PID: p.PID, UserDataDir: r.UserDataDir, Report: rep}
		if err != nil {
			rr.Err = err.Error()
			errs = append(errs, err)
		}
		if rep.ConfirmedGone {
			removeRecord(dir, r.Session, log)
			publishOrphan(o.Bus, r.Session, p.PID, r.UserDataDir)
		} else {
			// The record stays so that the next sweep tries again.
			busy = append(busy, proc.NewDirMatcher(r.UserDataDir))
		}
		log.Warn("ended a browser left behind by a previous daemon", "session", r.Session, "pid", p.PID,
			"confirmed_gone", rep.ConfirmedGone)
		res.Reaped = append(res.Reaped, rr)
	}

	if len(o.Roots) > 0 {
		strays, err := findStrays(self, o.Roots, busy)
		if err != nil {
			errs = append(errs, err)
		}
		for _, s := range strays {
			rep, err := proc.KillByUserDataDir(ctx, s.dir, proc.KillOptions{
				Roots: o.Roots, ClearLocks: true, TermGrace: o.TermGrace, KillGrace: o.KillGrace, Exclude: []int{self},
			})
			rr := Reaped{PID: s.pid, UserDataDir: s.dir, Report: rep}
			if err != nil {
				rr.Err = err.Error()
				errs = append(errs, err)
			}
			if rep.ConfirmedGone {
				publishOrphan(o.Bus, "", s.pid, s.dir)
			}
			log.Warn("ended a stray browser in a managed profile", "pid", s.pid, "user_data_dir", s.dir,
				"confirmed_gone", rep.ConfirmedGone)
			res.Reaped = append(res.Reaped, rr)
		}
	}
	return res, errors.Join(errs...)
}

type stray struct {
	pid int
	dir string
}

// findStrays lists one process per profile whose --user-data-dir lies
// inside roots (a browser, or a helper whose browser is gone), excluding
// self's descendants and busy profiles. KillByUserDataDir then ends every
// process of that profile.
func findStrays(self int, roots []string, busy []proc.DirMatcher) ([]stray, error) {
	procs, err := proc.List()
	if err != nil {
		return nil, err
	}
	mine := map[int]bool{self: true}
	for _, p := range proc.Descendants(procs, self) {
		mine[p.PID] = true
	}
	seen := map[string]bool{}
	var out []stray
	for _, p := range procs {
		if mine[p.PID] || p.Args == nil || p.Zombie {
			continue
		}
		dir := userDataDir(p.Args[min(1, len(p.Args)):])
		if dir == "" || !filepath.IsAbs(dir) || seen[dir] || !inside(dir, roots) {
			continue
		}
		if slices.ContainsFunc(busy, func(m proc.DirMatcher) bool { return m.Match(p) }) {
			continue
		}
		seen[dir] = true
		out = append(out, stray{pid: p.PID, dir: dir})
	}
	return out, nil
}

func userDataDir(args []string) string {
	for _, a := range args {
		for _, pre := range []string{"--user-data-dir=", "-user-data-dir="} {
			if v, ok := strings.CutPrefix(a, pre); ok {
				return v
			}
			// Chrome on Windows takes switches in any letter case.
			if runtime.GOOS == "windows" && len(a) > len(pre) && strings.EqualFold(a[:len(pre)], pre) {
				return a[len(pre):]
			}
		}
	}
	return ""
}

// inside reports whether dir lies strictly inside one of roots, comparing
// both the given and the symlink-resolved spellings.
func inside(dir string, roots []string) bool {
	forms := func(p string) []string {
		out := []string{filepath.Clean(p)}
		// dir comes from another process's command line: on Windows a share or device path is
		// never resolved (that would connect to it).
		if winpath.Guard(p) != nil {
			out = nil
		} else if r, err := filepath.EvalSymlinks(p); err == nil && filepath.Clean(r) != out[0] {
			out = append(out, filepath.Clean(r))
		}
		if runtime.GOOS == "windows" { // paths there are case-insensitive
			for i := range out {
				out[i] = strings.ToLower(out[i])
			}
		}
		return out
	}
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		for _, r := range forms(root) {
			if r == "/" {
				continue
			}
			for _, d := range forms(dir) {
				if strings.HasPrefix(d, r+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	return false
}

// daemonAlive reports whether pid is a running process. A pid that has
// been reused by an unrelated process counts as alive, which errs on the
// side of leaving browsers alone.
func daemonAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

func removeRecord(dir, session string, log *slog.Logger) {
	if dir == "" {
		return
	}
	if err := proc.RemoveRunRecord(dir, session); err != nil {
		log.Warn("could not remove a run record", "session", session, "err", err)
	}
}

func publishOrphan(bus events.Bus, session string, pid int, dir string) {
	if bus == nil {
		return
	}
	raw, _ := json.Marshal(map[string]any{"reason": ReasonOrphanReaped, "pid": pid, "user_data_dir": dir})
	bus.Publish(events.Event{Session: session, Type: EventExited, Data: raw})
}
