package session

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// Leftovers: what a close could not free at once. A close that cannot confirm every process of
// the browser gone keeps the session's throwaway profile directory: either some process may still
// run (BROWSER_CLOSE_INCOMPLETE), or the browser has stopped and some of its processes are still
// finishing their termination (on Windows: exit code set, handle not yet signalled), so they may
// still hold its files (the close succeeds, with its cleanup deferred). In the second case a
// named profile stays bound too, so that no new browser starts on files the old one still holds.
//
// The manager keeps such a leftover in a list and looks again later, through the launcher's own
// re-check (a later Close of a browser that was not confirmed gone ends nothing new but looks once
// more and cleans up): after every session close and on every reaper tick, in the background and
// spaced out, at once when a new session wants the named profile, and once more at Shutdown. When
// the browser is confirmed gone, the named profile is released, and the throwaway directory is
// removed once no running process uses it (guarded as always: a plain directory directly inside
// the ephemeral root). After leftoverTries looks the leftover is let go of (the profile released,
// the directory unlocked); the start-up sweep of the next daemon (sweepEphemeral) removes the
// directory once nothing uses it. A persistent profile is never removed here.

const (
	// leftoverTries bounds the looks at one leftover.
	leftoverTries = 12
	// leftoverFirst is the wait before the first look; each later one waits twice as long, up to
	// leftoverMaxWait.
	leftoverFirst   = 5 * time.Second
	leftoverMaxWait = 5 * time.Minute
	// leftoverBudget bounds one look (the launcher's re-check waits for the processes for up to
	// its drain budget otherwise, and for processes finishing their termination for its grace).
	leftoverBudget = 3 * time.Second
)

// leftover is what a close kept: the throwaway profile and, for a close with its cleanup
// deferred, the named profile's binding. The throwaway profile's lock stays held while it is on
// the list, so another daemon's sweep leaves it alone; the binding keeps the named profile in use.
type leftover struct {
	id string
	// eph is the throwaway profile (nil when the session had none, or once it is removed).
	eph *ephemeralDir
	// binding is the named profile held until the browser is confirmed gone (nil when none).
	binding *profile.Binding
	// recheck looks at the browser again (the launcher's re-check) and reports how that went.
	recheck func(ctx context.Context) (launcher.CloseReport, error)
	tries   int
	next    time.Time

	// look is held during a look (a background round and a create that wants the profile may
	// look at the same leftover); settled says a look has freed everything.
	look    sync.Mutex
	settled bool
}

// keepLeftover puts what the close of id could not free on the list of leftovers to look at
// again: the throwaway profile eph (may be nil) and, when the close's cleanup was deferred, the
// named profile's binding b (may be nil; the caller has not released it). rep is that close's
// report.
func (m *Manager) keepLeftover(id string, eph *ephemeralDir, b *profile.Binding, rep launcher.CloseReport,
	recheck func(ctx context.Context) (launcher.CloseReport, error)) {
	if eph == nil && b == nil {
		return
	}
	m.lmu.Lock()
	if m.leftovers == nil {
		m.leftovers = map[string]*leftover{}
	}
	old := m.leftovers[id]
	m.leftovers[id] = &leftover{id: id, eph: eph, binding: b, recheck: recheck, next: time.Now().Add(leftoverFirst)}
	m.lmu.Unlock()
	if old != nil {
		old.look.Lock()
		if old.eph != nil && old.eph != eph {
			old.eph.unlock()
		}
		if old.binding != nil && old.binding != b {
			old.binding.Release()
		}
		old.look.Unlock()
	}
	args := []any{"session", id}
	if eph != nil {
		args = append(args, "dir", eph.dir)
	}
	if b != nil {
		args = append(args, "profile", b.Name())
	}
	if rep.CleanupDeferred {
		args = append(args, "finishing", fmt.Sprint(rep.Finishing))
		m.log.Warn("the session's browser has stopped, but some of its processes are still finishing their termination: "+
			"its profile is kept (and in use) until they are gone, and looked at again later", args...)
		return
	}
	m.log.Warn("kept a throwaway profile: its browser could not be confirmed gone; it is looked at again later", args...)
}

// kickLeftovers looks at the leftovers that are due, in the background (one round at a time). It
// does nothing once the manager is stopping: Shutdown looks at them itself.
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

// retryLeftovers looks at the leftovers (all of them when all, else those due), each look bounded
// by leftoverBudget and ctx. m.leftoverRun is held.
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
		freed := m.lookOnce(lctx, l)
		cancel()
		m.lmu.Lock()
		if m.leftovers[l.id] != l {
			m.lmu.Unlock()
			continue
		}
		l.tries++
		giveUp := !freed && l.tries >= leftoverTries
		if freed || giveUp {
			delete(m.leftovers, l.id)
		} else {
			l.next = time.Now().Add(min(leftoverFirst<<l.tries, leftoverMaxWait))
		}
		m.lmu.Unlock()
		if giveUp {
			m.letGo(l, "let go of what a close kept after looking at its browser again many times; the next start-up sweep removes the throwaway profile",
				"looks", l.tries)
		}
	}
}

// lookOnce looks at l once (unless a look has already freed it) and reports whether everything
// it held is freed.
func (m *Manager) lookOnce(ctx context.Context, l *leftover) bool {
	l.look.Lock()
	defer l.look.Unlock()
	if !l.settled {
		l.settled = m.lookAgain(ctx, l)
	}
	return l.settled
}

// lookAgain checks a leftover once and frees what is safe to free: the named profile once the
// browser is confirmed gone, the throwaway directory once in addition no running process uses it.
// It reports whether everything is freed. l.look is held.
func (m *Manager) lookAgain(ctx context.Context, l *leftover) bool {
	if l.binding == nil && l.eph != nil {
		if _, err := os.Lstat(l.eph.dir); os.IsNotExist(err) {
			l.eph.unlock()
			l.eph = nil
			return true
		}
	}
	if m.idInUse(l.id) {
		return false
	}
	rep, err := l.recheck(ctx)
	if !rep.ConfirmedGone {
		m.log.Info("a leftover's browser is still not confirmed gone", "session", l.id,
			"finishing", fmt.Sprint(rep.Finishing), "err", err)
		return false
	}
	if l.binding != nil {
		l.binding.Release()
		m.log.Info("released a profile kept after its browser's close: the browser is confirmed gone",
			"session", l.id, "profile", l.binding.Name())
		l.binding = nil
	}
	if l.eph == nil {
		return true
	}
	if _, err := os.Lstat(l.eph.dir); os.IsNotExist(err) {
		l.eph.unlock()
		l.eph = nil
		return true
	}
	if dirUsed(l.eph.userData()) {
		return false
	}
	if err := profile.RemoveOwnedDir(l.eph.dir, l.eph.root); err != nil {
		m.log.Warn("kept a throwaway profile directory", "dir", l.eph.dir, "err", err)
		return false
	}
	l.eph.unlock()
	m.log.Info("removed a throwaway profile kept after its browser's close", "session", l.id, "dir", l.eph.dir)
	l.eph = nil
	return true
}

// letGo releases what l still holds without removing anything, and logs why.
func (m *Manager) letGo(l *leftover, msg string, args ...any) {
	l.look.Lock()
	defer l.look.Unlock()
	args = append([]any{"session", l.id}, args...)
	if l.eph != nil {
		l.eph.unlock()
		args = append(args, "dir", l.eph.dir)
		l.eph = nil
	}
	if l.binding != nil {
		l.binding.Release()
		args = append(args, "profile", l.binding.Name())
		l.binding = nil
	}
	m.log.Warn(msg, args...)
}

// profileLeftover returns the leftover that holds the named profile pname, or nil.
func (m *Manager) profileLeftover(pname string) *leftover {
	m.lmu.Lock()
	defer m.lmu.Unlock()
	for _, l := range m.leftovers {
		if l.binding != nil && l.binding.Name() == pname {
			return l
		}
	}
	return nil
}

// settleProfile looks at once (bounded by leftoverBudget and ctx) at the leftover that holds the
// named profile pname, if there is one, and drops it from the list when that look freed it. It
// returns nil when no leftover holds the profile any more, else an error saying why it is still
// in use (a PROFILE_IN_USE error wrapping inUse).
func (m *Manager) settleProfile(ctx context.Context, pname string, inUse error) error {
	l := m.profileLeftover(pname)
	if l == nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, leftoverBudget)
	freed := m.lookOnce(lctx, l)
	cancel()
	if !freed {
		l.look.Lock()
		held := l.binding != nil
		l.look.Unlock()
		if held {
			return action.Wrap(inUse, profile.CodeInUse,
				fmt.Sprintf("profile %q is still in use: the browser of its last session has stopped, but some of its processes are still finishing their termination", pname),
				"Retry in a few seconds.")
		}
		return nil
	}
	m.lmu.Lock()
	if m.leftovers[l.id] == l {
		delete(m.leftovers, l.id)
	}
	m.lmu.Unlock()
	return nil
}

// idInUse reports whether id is a live session's or a warm browser's. A crashed session that is
// still listed but has freed what it held (its leftover is what it kept) does not count.
func (m *Manager) idInUse(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.poolIDs[id] {
		return true
	}
	s := m.byID[id]
	if s == nil {
		return false
	}
	select {
	case <-s.freed:
		return false
	default:
		return true
	}
}

// dirUsed reports whether a running process uses dir as its --user-data-dir. A process still
// finishing its termination counts as using it (it may still hold its files). When the processes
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

// stopLeftovers looks at every leftover once more (bounded by ctx) and lets go of the ones still
// kept (Shutdown). The background looks stop first.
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
		m.letGo(l, "kept a throwaway profile whose browser could not be confirmed gone; the next start-up sweep removes it")
	}
}
