package session

// WarmPool hands out pre-launched throwaway sessions to cut start-up latency. Only throwaway
// sessions whose configuration equals the defaults are eligible; persistent-profile sessions
// are never pooled (a profile serves one session at a time). The pool itself is not built yet:
// NoPool is the only implementation.
type WarmPool interface {
	// Take returns a warm session for cfg, if one is ready.
	Take(cfg Config) (*Session, bool)
	// Return offers a session back to the pool; the pool may close it.
	Return(s *Session)
}

// NoPool is a WarmPool that never has a session.
type NoPool struct{}

// Take implements WarmPool.
func (NoPool) Take(Config) (*Session, bool) { return nil, false }

// Return implements WarmPool.
func (NoPool) Return(*Session) {}
