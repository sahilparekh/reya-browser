package session

import (
	"context"
	"time"
)

func (m *Manager) reaper(every time.Duration) {
	defer m.bg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-m.stopReaper:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			m.Reap(ctx)
			cancel()
		}
	}
}

// reapableLocked reports whether s may be closed for idleness: idle for its idle timeout, no
// command running, not paused, downloading or waiting for a login, and not held by a live
// owner. s.mu is held.
func (m *Manager) reapableLocked(s *Session, now time.Time) bool {
	timeout := s.idleTimeout()
	if timeout <= 0 || s.closeStarted || s.busy > 0 || len(s.holds) > 0 {
		return false
	}
	if s.state != StateReady && s.state != StateCrashed {
		return false
	}
	if now.Sub(s.lastUsed) < timeout {
		return false
	}
	if s.lease != nil {
		if alive, _ := liveness(s.lease, now, false, m.pidAlive); alive {
			return false
		}
	}
	return true
}

// Reap closes every session that has been idle beyond its idle timeout and that no live owner
// holds (the reaper calls it on every tick). Throwaway profiles are deleted with their
// sessions; "default" is recreated on demand. It returns the ids of the sessions it closed.
func (m *Manager) Reap(ctx context.Context) []string {
	now := m.now()
	var victims []*Session
	m.mu.Lock()
	for _, s := range m.byID {
		s.mu.Lock()
		if m.reapableLocked(s, now) {
			// Claim it while both locks are held, so no call can start using it in between.
			s.state = StateClosing
			s.closeReason = ReasonIdle
			victims = append(victims, s)
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()
	ids := make([]string, 0, len(victims))
	for _, s := range victims {
		m.closeSession(ctx, s, ReasonIdle, nil)
		ids = append(ids, s.id)
	}
	return ids
}
