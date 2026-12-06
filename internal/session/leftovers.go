package session

import (
	"context"
	"os"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// Leftover throwaway profiles. A close that cannot confirm every process of the browser gone
// (BROWSER_CLOSE_INCOMPLETE: one was still finishing its termination when the wait ran out)
// keeps the session's throwaway profile directory. The manager keeps it in a list and looks
// again later, through the launcher's own re-check (a later Close of a browser that was not
// confirmed gone ends nothing new but looks once more and cleans up): after every session close
// and on every reaper tick, in the background and spaced out, and once more at Shutdown. When
// the browser is confirmed gone and no running process uses the directory, it is removed (guarded
// as always: a plain directory directly inside the ephemeral root). After leftoverTries looks the
// directory is let go of; the start-up sweep of the next daemon (sweepEphemeral) removes it once
// nothing uses it. Only throwaway directories are ever on the list: a persistent profile is never
// removed here.

const (
	// leftoverTries bounds the looks at one leftover directory.
	leftoverTries = 12
	// leftoverFirst is the wait before the first look; each later one waits twice as long, up to
	// leftoverMaxWait.
	leftoverFirst   = 5 * time.Second
	leftoverMaxWait = 5 * time.Minute
	// leftoverBudget bounds one look in the background (the launcher's re-check waits for the
	// processes for up to its drain budget otherwise).
	leftoverBudget = 3 * time.Second
)

// leftover is the throwaway profile of a browser that could not be confirmed gone. Its lock stays
// held while it is on the list, so another daemon's sweep leaves it alone.
type leftover struct {
	id  string
	eph *ephemeralDir
	// recheck looks at the browser again (the launcher's re-check) and reports how that went.
	recheck func(ctx context.Context) (launcher.CloseReport, error)
	tries   int
	next    time.Time
}

// keepLeftover puts the throwaway profile of id on the list of directories to look at again.
func (m *Manager) keepLeftover(id string, eph *ephemeralDir, recheck func(ctx context.Context) (launcher.CloseReport, error)) {
	m.lmu.Lock()
	if m.leftovers == nil {
		m.leftovers = map[string]*leftover{}
	}
	if old := m.leftovers[id]; old != nil && old.eph != eph {
		old.eph.unlock()
	}
	m.leftovers[id] = &leftover{id: id, eph: eph, recheck: recheck, next: time.Now().Add(leftoverFirst)}
	m.lmu.Unlock()
	m.log.Warn("kept a throwaway profile: its browser could not be confirmed gone; it is looked at again later",
		"session", id, "dir", eph.dir)
}

// kickLeftovers looks at the leftover directories that are due, in the background (one round at
// a time). It does nothing once the manager is stopping: Shutdown looks at them itself.
func (m *Manager) kickLeftovers() {
	m.lmu.Lock()
	if len(m.leftovers) == 0 || m.leftoverStop {
		m.lmu.Unlock()
		return
	}
	m.bg.Add(1)
	m.lmu.Unlock()
	go func() {
		defer m.bg.Done()
		if !m.leftoverRun.TryLock() {
			return // a round is under way
		}
		defer m.leftoverRun.Unlock()
		m.retryLeftovers(context.Background(), false)
	}()
}

// retryLeftovers looks at the leftover directories (all of them when all, else those due), each
// look bounded by leftoverBudget and ctx, and removes each one whose browser is confirmed gone
// and that no running process uses. m.leftoverRun is held.
func (m *Manager) retryLeftovers(ctx context.Context, all bool) {
	now := time.Now()
	m.lmu.Lock()
	var due []*leftover
	for _, l := range m.leftovers {
		if all || !now.Before(l.next) {
			due = append(due, l)
		}
	}
	m.lmu.Unlock()
	for _, l := range due {
		if ctx.Err() != nil {
			return
		}
		lctx, cancel := context.WithTimeout(ctx, leftoverBudget)
		removed := m.lookAgain(lctx, l)
		cancel()
		m.lmu.Lock()
		if m.leftovers[l.id] != l {
			m.lmu.Unlock()
			continue
		}
		l.tries++
		giveUp := !removed && l.tries >= leftoverTries
		if removed || giveUp {
			delete(m.leftovers, l.id)
		} else {
			l.next = time.Now().Add(min(leftoverFirst<<l.tries, leftoverMaxWait))
		}
		m.lmu.Unlock()
		if giveUp {
			l.eph.unlock()
			m.log.Warn("let go of a throwaway profile whose browser could not be confirmed gone; the next start-up sweep removes it",
				"session", l.id, "dir", l.eph.dir, "looks", l.tries)
		}
	}
}

// lookAgain checks a leftover directory once and removes it when that is safe. It reports
// whether the directory is gone.
func (m *Manager) lookAgain(ctx context.Context, l *leftover) bool {
	if _, err := os.Lstat(l.eph.dir); os.IsNotExist(err) {
		l.eph.unlock()
		return true
	}
	if m.idInUse(l.id) {
		return false
	}
	rep, err := l.recheck(ctx)
	if !rep.ConfirmedGone {
		m.log.Info("a leftover throwaway profile's browser is still not confirmed gone", "session", l.id, "err", err)
		return false
	}
	if dirUsed(l.eph.userData()) {
		return false
	}
	if err := profile.RemoveOwnedDir(l.eph.dir, l.eph.root); err != nil {
		m.log.Warn("kept a throwaway profile directory", "dir", l.eph.dir, "err", err)
		return false
	}
	l.eph.unlock()
	m.log.Info("removed a throwaway profile kept after an incomplete close", "session", l.id, "dir", l.eph.dir)
	return true
}

// idInUse reports whether id is a live session's or a warm browser's.
func (m *Manager) idInUse(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byID[id] != nil || m.poolIDs[id]
}

// dirUsed reports whether a running process uses dir as its --user-data-dir. When the processes
// cannot be listed, the directory counts as used.
func dirUsed(dir string) bool {
	procs, err := proc.List()
	if err != nil {
		return true
	}
	match := proc.NewDirMatcher(dir)
	for _, p := range procs {
		if !p.Zombie && match.Match(p) {
			return true
		}
	}
	return false
}

// stopLeftovers looks at every leftover directory once more (bounded by ctx) and lets go of the
// ones still kept (Shutdown). The background looks stop first.
func (m *Manager) stopLeftovers(ctx context.Context) {
	m.lmu.Lock()
	m.leftoverStop = true
	m.lmu.Unlock()
	m.leftoverRun.Lock()
	defer m.leftoverRun.Unlock()
	m.retryLeftovers(ctx, true)
	m.lmu.Lock()
	rest := m.leftovers
	m.leftovers = nil
	m.lmu.Unlock()
	for _, l := range rest {
		l.eph.unlock()
		m.log.Warn("kept a throwaway profile whose browser could not be confirmed gone; the next start-up sweep removes it",
			"session", l.id, "dir", l.eph.dir)
	}
}
