package config

import "time"

// Pool configures the warm pool: browsers started ahead of time, so that a new session gets one
// at once instead of waiting a second or more for a browser to start.
//
// Only sessions with a throwaway profile and the default launch settings are served from it:
// headless (browser.headless = true, or auto without a display), the default engine and window,
// no proxy (and no proxy.default), and no own locale, time zone or download folder. A session
// with a saved profile, or that asks for anything else decided at launch, starts its own browser
// as before. A pooled browser has visited nothing, holds no secret and belongs to no agent until
// it is handed out; it gets its persona as a new session's browser does. Only the background
// service (the daemon) runs the pool; an mcp process running its own engine, tool, login and
// replay do not.
type Pool struct {
	// Size is how many browsers the pool keeps ready; 0 (the default) turns it off. Pooled
	// browsers count against sessions.max together with the sessions: the pool fills only the
	// room the sessions leave and gives a browser up before a session would exceed the limit.
	Size int `toml:"size"`
	// MaxAge replaces a pooled browser this long after it started.
	MaxAge Duration `toml:"max_age"`
	// MinFreeMemoryMB: when the machine has less memory available than this, in MiB, the pool
	// ends its browsers (one at a time) and starts none; 0 turns the check off.
	MinFreeMemoryMB int `toml:"min_free_memory_mb"`
}

// MaxPoolSize is the largest pool.size.
const MaxPoolSize = 16

func defaultPool() Pool { return Pool{MaxAge: Duration(10 * time.Minute), MinFreeMemoryMB: 1024} }

// check validates pool.*; sessions is sessions.max.
func (p Pool) check(sessions int, bad func(key, format string, args ...any)) {
	switch {
	case p.Size < 0 || p.Size > MaxPoolSize:
		bad("pool.size", "%d must be between 0 (off) and %d", p.Size, MaxPoolSize)
	case p.Size > sessions && sessions >= 1:
		bad("pool.size", "%d is more than sessions.max (%d); pooled browsers count against it", p.Size, sessions)
	}
	if d := p.MaxAge.Std(); d < 30*time.Second || d > 24*time.Hour {
		bad("pool.max_age", "%s must be between 30s and 24h", p.MaxAge)
	}
	if v := p.MinFreeMemoryMB; v < 0 || v > 1<<20 {
		bad("pool.min_free_memory_mb", "%d must be between 0 (no check) and %d", v, 1<<20)
	}
}
