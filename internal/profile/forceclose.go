package profile

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// EndedByBrowserClose marks a process that ended after a graceful close of our own session,
// before any signal was sent.
const EndedByBrowserClose proc.EndedBy = "browser_close"

// ForceCloseOptions configures ForceClose.
type ForceCloseOptions struct {
	// TermGrace and KillGrace bound the waits after SIGTERM and SIGKILL (3 s and 2 s if zero).
	TermGrace, KillGrace time.Duration
	// Closed lists processes already ended by closing our own session gracefully; they are
	// reported first.
	Closed []proc.KilledProcess
	// Session is used in the profile.force_closed event.
	Session string
}

// ForceCloseResult reports a force close.
type ForceCloseResult struct {
	Profile       string               `json:"profile"`
	UserDataDir   string               `json:"user_data_dir"`
	PIDs          []proc.KilledProcess `json:"pids"`
	ConfirmedGone bool                 `json:"confirmed_gone"`
	LocksCleared  []string             `json:"locks_cleared"`
	Summary       string               `json:"summary"`
}

// ForceClose ends every process started with the profile's user-data-dir, and their
// descendants: SIGTERM, then SIGKILL, each pid re-checked against its start time before every
// signal. Once nothing is left, the browser's lock files are removed. Processes of other
// profiles, and this daemon, are never touched. The profile's own lock is not taken: this is
// the last resort for a stuck browser. When not every process can be confirmed gone, the result
// comes with a FORCE_CLOSE_INCOMPLETE error.
func (s *Store) ForceClose(ctx context.Context, name string, o ForceCloseOptions) (ForceCloseResult, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return ForceCloseResult{}, err
	}
	res, err := forceCloseDir(ctx, filepath.Join(dir, UserDataDir), []string{s.root}, o)
	res.Profile = n
	res.Summary = fmt.Sprintf("Profile '%s': %s.", n, res.Summary)
	if err == nil || action.CodeOf(err) == CodeForceCloseIncomplete {
		s.publish(o.Session, EventForceClosed, map[string]any{
			"profile": n, "confirmed_gone": res.ConfirmedGone, "pids": len(res.PIDs), "locks_cleared": res.LocksCleared,
		})
	}
	return res, err
}

// ForceCloseDir is ForceClose for a user-data-dir given as a path. The path must have the shape
// <root>/<name>/user-data for one of roots (the profile root, or the throwaway-profile root),
// with a valid name and no symlinks; anything else is refused before a process is looked at.
func ForceCloseDir(ctx context.Context, dir string, roots []string, o ForceCloseOptions) (ForceCloseResult, error) {
	return forceCloseDir(ctx, dir, roots, o)
}

func forceCloseDir(ctx context.Context, dir string, roots []string, o ForceCloseOptions) (ForceCloseResult, error) {
	res := ForceCloseResult{UserDataDir: dir, PIDs: []proc.KilledProcess{}, LocksCleared: []string{}}
	root, err := checkUserDataPath(dir, roots)
	if err != nil {
		return res, err
	}
	term, kill := o.TermGrace, o.KillGrace
	if term <= 0 {
		term = 3 * time.Second
	}
	if kill <= 0 {
		kill = 2 * time.Second
	}
	rep, err := proc.KillByUserDataDir(ctx, dir, proc.KillOptions{
		Roots: []string{root}, ClearLocks: true, TermGrace: term, KillGrace: kill,
	})
	res.PIDs = append(append(res.PIDs, o.Closed...), rep.PIDs...)
	res.ConfirmedGone = rep.ConfirmedGone
	if rep.LocksCleared != nil {
		res.LocksCleared = rep.LocksCleared
	}
	rep.PIDs = res.PIDs
	res.Summary = rep.Summary()
	if err != nil {
		return res, err
	}
	if !res.ConfirmedGone {
		return res, action.New(CodeForceCloseIncomplete,
			"could not confirm that every browser process of "+dir+" is gone: "+res.Summary,
			"Retry; if processes survive, end them by hand (they are listed in the result).")
	}
	return res, nil
}

// checkUserDataPath validates dir = <root>/<name>/user-data and returns the matching root.
func checkUserDataPath(dir string, roots []string) (string, error) {
	refuse := func(why string) (string, error) {
		return "", action.New(CodePathRefused, fmt.Sprintf("refusing to force close %s: %s", dir, why),
			"Only browsers on Reya Browser's own profiles can be force closed; give a profile name.")
	}
	if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return refuse("not a clean absolute path")
	}
	if filepath.Base(dir) != UserDataDir {
		return refuse("not a profile's user-data directory")
	}
	profileDir := filepath.Dir(dir)
	if _, err := NormalizeName(filepath.Base(profileDir)); err != nil && !isSessionDirName(filepath.Base(profileDir)) {
		return refuse("not inside a profile directory")
	}
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) || launcher.CheckManagedRoot(r) != nil {
			continue
		}
		if !directChild(profileDir, r) || !strictlyInside(dir, r) {
			continue
		}
		for _, p := range []string{profileDir, dir} {
			if err := plainDir(p); err != nil {
				if action.CodeOf(err) == CodePathRefused {
					return "", err
				}
			}
		}
		return r, nil
	}
	return refuse("it is not inside a managed profile directory")
}

// isSessionDirName accepts the directory names the session manager uses for throwaway
// profiles (session ids and session names).
func isSessionDirName(name string) bool {
	if name == "" || len(name) > 128 || name[0] == '.' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
