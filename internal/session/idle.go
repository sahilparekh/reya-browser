package session

// StopIfIdle refuses new sessions from now on, as Shutdown does, but only when no session
// exists, not even one still being created (a create holds its place in the manager from the
// moment it is admitted). The check and the refusal happen under one lock, so no session can
// start between them. It reports whether the manager was idle and now refuses new sessions;
// the caller then stops the service. Warm pool browsers do not count: they belong to no one.
func (m *Manager) StopIfIdle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.byID) > 0 {
		return false
	}
	m.stopping = true
	return true
}
