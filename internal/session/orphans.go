package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// gracefulKillWait bounds the graceful close of our own session before a force close.
const gracefulKillWait = 1500 * time.Millisecond

// SweepResult reports what SweepOrphans did.
type SweepResult struct {
	// Browsers is the supervisor's sweep of browsers left behind by a previous daemon.
	Browsers supervisor.SweepResult `json:"browsers"`
	// EphemeralDirs lists the throwaway profile directories that were removed.
	EphemeralDirs []string `json:"ephemeral_dirs"`
}

// SweepOrphans runs once when the daemon starts, before any session: it ends browsers a
// previous daemon left running on our profiles (by run record, or found by their
// --user-data-dir inside our roots and not owned by a live daemon), then removes throwaway
// profile directories that no daemon holds and no process uses.
func (m *Manager) SweepOrphans(ctx context.Context) (SweepResult, error) {
	res := SweepResult{EphemeralDirs: []string{}}
	var errs []error
	br, err := supervisor.SweepOrphans(ctx, supervisor.SweepOptions{
		RunDir: m.o.RunDir, Roots: m.roots(), Bus: m.o.Bus, Logger: m.log, Spare: m.lockedUserDataDirs(),
	})
	res.Browsers = br
	if err != nil {
		errs = append(errs, err)
	}
	dirs, err := m.sweepEphemeral()
	res.EphemeralDirs = dirs
	if err != nil {
		errs = append(errs, err)
	}
	if len(br.Reaped) > 0 || len(dirs) > 0 {
		m.publish("", profile.EventOrphansSwept, map[string]any{
			"browsers": len(br.Reaped), "stale_records": len(br.StaleRecords), "ephemeral_dirs": len(dirs),
		})
	}
	return res, errors.Join(errs...)
}

// lockedUserDataDirs lists the browser directories, persistent and throwaway, whose lock a
// live process holds: another daemon (whose run records may live elsewhere) or our own
// sessions. The sweep never ends a browser on them.
func (m *Manager) lockedUserDataDirs() []string {
	var out []string
	for _, root := range m.roots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if profile.LockHeld(filepath.Join(dir, profile.LockFile)) {
				out = append(out, filepath.Join(dir, profile.UserDataDir))
			}
		}
	}
	return out
}

// sweepEphemeral removes throwaway profile directories that are not one of our sessions, whose
// lock no process holds, and that no running process uses as its --user-data-dir.
func (m *Manager) sweepEphemeral() ([]string, error) {
	root := m.o.EphemeralRoot
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []string{}, nil
		}
		return []string{}, err
	}
	procs, err := proc.List()
	if err != nil {
		// Without a process listing nothing proves a directory unused.
		return []string{}, action.Wrap(err, proc.CodeListFailed, "could not list processes; kept every throwaway profile", "")
	}
	m.mu.Lock()
	ours := map[string]bool{}
	for id := range m.byID {
		ours[id] = true
	}
	for id := range m.poolIDs {
		ours[id] = true // a warm pool's browser
	}
	m.mu.Unlock()
	removed := []string{}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 || ours[e.Name()] || !idRE.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		lock, held, err := profile.TryLock(filepath.Join(dir, profile.LockFile))
		if err != nil || held {
			continue
		}
		match := proc.NewDirMatcher(filepath.Join(dir, profile.UserDataDir))
		used := false
		for _, p := range procs {
			if !p.Zombie && match.Match(p) {
				used = true
				break
			}
		}
		if !used {
			if err := profile.RemoveOwnedDir(dir, root); err != nil {
				m.log.Warn("kept a stale throwaway profile", "dir", dir, "err", err)
			} else {
				removed = append(removed, dir)
			}
		}
		lock.Unlock()
	}
	return removed, nil
}

// KillProfile force-closes every browser process on a persistent profile (a stuck window).
// Every session of ours on the profile is closed first, gracefully and briefly, live ones
// first. Humans may always do this. Another caller is refused while a live owner other than
// itself holds any of those sessions, and while another process (another daemon) holds the
// profile's lock: its browser is not ours to kill.
func (m *Manager) KillProfile(ctx context.Context, c Caller, name string) (profile.ForceCloseResult, []Notice, error) {
	if err := c.validate(); err != nil {
		return profile.ForceCloseResult{}, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	pname, err := profile.NormalizeName(name)
	if err != nil {
		return profile.ForceCloseResult{}, notices, err
	}
	var ours []*Session
	m.mu.Lock()
	for _, o := range m.byID {
		if o.profile == pname {
			ours = append(ours, o)
		}
	}
	m.mu.Unlock()
	// Live sessions first: they are closed properly (closed, killed), and a crashed one next to
	// them is only cleaned up.
	rank := func(s *Session) int {
		switch s.State() {
		case StateReady, StateStarting:
			return 0
		case StateClosing:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(ours, func(a, b *Session) int { return rank(a) - rank(b) })

	if !c.Human {
		now := m.now()
		for _, s := range ours {
			s.mu.Lock()
			if l := s.lease; l != nil && l.Owner != c.Owner {
				if alive, how := liveness(l, now, s.pausedLocked(), m.pidAlive); alive {
					err := leasedError(s.label(), l, how, now.Sub(s.lastUsed), s.urlLocked(), true)
					s.mu.Unlock()
					return profile.ForceCloseResult{}, notices, err
				}
			}
			s.mu.Unlock()
		}
		// A profile held only because its last browser is still finishing its termination is
		// ours: look at it once more, and force-close it if still held.
		_ = m.settleProfile(ctx, pname, nil)
		if by := m.o.Profiles.InUseBy(pname); by != "" && !m.isOurSession(by) && m.profileLeftover(pname) == nil {
			return profile.ForceCloseResult{}, notices, action.New(profile.CodeInUse,
				fmt.Sprintf("profile %q is in use by another Reya Browser process (%s)", pname, by),
				"Close the session in that process, or ask the user to force-close the profile.")
		}
	}

	var closed []proc.KilledProcess
	for _, s := range ours {
		gctx, cancel := context.WithTimeout(ctx, gracefulKillWait)
		m.closeSession(gctx, s, ReasonKilled, &c)
		cancel()
		s.mu.Lock()
		rep := s.closeRep
		s.mu.Unlock()
		if rep != nil && rep.PID > 0 && !rep.AlreadyExited {
			ended := rep.EndedBy
			if ended == proc.EndedByBrowser {
				ended = profile.EndedByBrowserClose
			}
			closed = append(closed, proc.KilledProcess{PID: rep.PID, EndedBy: ended, Gone: rep.EndedBy != ""})
		}
	}
	res, err := m.o.Profiles.ForceClose(ctx, pname, profile.ForceCloseOptions{Closed: closed})
	if res.ConfirmedGone {
		_ = m.settleProfile(ctx, pname, nil)
	}
	return res, notices, err
}

// isOurSession reports whether id is a session of this manager.
func (m *Manager) isOurSession(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byID[id] != nil
}
