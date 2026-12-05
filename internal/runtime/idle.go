package runtime

// StopIfIdle makes the engine refuse new sessions when, and only when, it has none (see
// session.Manager.StopIfIdle). It is the first step of a stop that must not close anyone's work.
func (s *Service) StopIfIdle() bool { return s.mgr.StopIfIdle() }
