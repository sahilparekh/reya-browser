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
	m.expirePauses()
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
	// Throwaway profiles kept after an incomplete close are looked at again (see leftovers.go).
	m.kickLeftovers()
	return ids
}

// expirePauses ends what a pause does once it has lasted MaxPause: an agent's own pause is
// lifted (session.pause_expired, then session.resumed); any other pause (the operator's, the
// service's, a sign-in) stays and keeps refusing agents, but no longer holds the session open:
// the idle policy may close it like one nobody uses. Nothing resumes an operator's pause.
func (m *Manager) expirePauses() {
	if m.o.MaxPause <= 0 {
		return
	}
	now := m.now()
	m.mu.Lock()
	all := make([]*Session, 0, len(m.byID))
	for _, s := range m.byID {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		p := s.pause
		// A pause a person is working in from the live view does not expire under them; it may
		// once they let go of it.
		if p == nil || p.expired || now.Sub(p.info.Since) < m.o.MaxPause || p.info.Person == PersonInControl {
			s.mu.Unlock()
			continue
		}
		p.expired = true
		info := s.pauseInfoLocked(now)
		s.mu.Unlock()
		lifted := info.By == PauseByAgent
		m.publish(s.id, EventPauseExpired, map[string]any{"name": s.name, "pause_id": info.ID, "by": string(info.By),
			"kind": info.Kind, "paused_s": info.AgeS, "lifted": lifted})
		if lifted {
			_, _ = m.resume(s, Caller{Owner: info.Owner}, info.ID, false, PauseByAuto)
			continue
		}
		p.release() // the session may now be closed for idleness
	}
}
