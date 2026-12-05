package session

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// CodeProfileNotAllowed: the caller's API key does not allow this persistent profile.
const CodeProfileNotAllowed action.Code = "PROFILE_NOT_ALLOWED"

// Tenants keep agents that sign in with different API keys apart. A session belongs to the
// tenant of the caller that made it. A caller finds, lists, reads and drives only sessions of
// its own tenant: another tenant's session is "not found" to it, is never its implicit
// default, and is left out of lists and of the holders a limit error names. Callers on this
// machine (the agent token, MCP over stdio, the CLI) share the empty tenant, so with no keys
// nothing changes. A Human caller (an operator) sees every session.

// Limits bound what a caller may open, for an API key's restrictions.
type Limits struct {
	// MaxSessions bounds the sessions of the caller's tenant open at once (0: half the service's
	// limit, at least one).
	MaxSessions int
	// Profiles are the persistent profiles the caller may open; "*" allows any. Empty allows
	// throwaway sessions only.
	Profiles []string
	// Group, when set, is a prefix of tenants that share MaxSessions: the tenants a front's key
	// acts for (each kept apart from the others) count together against the key's bound.
	Group string
}

// AllowsProfile reports whether l lets a caller open the persistent profile name (normalized).
// A nil l allows every profile.
func (l *Limits) AllowsProfile(name string) bool { return l.allowsProfile(name) }

// allowsProfile reports whether l lets a caller open the persistent profile name (normalized).
func (l *Limits) allowsProfile(name string) bool {
	return l == nil || slices.Contains(l.Profiles, "*") || slices.Contains(l.Profiles, name)
}

// visibleTo reports whether c may know of s. The tenant never changes once s is registered,
// so no lock is needed.
func (s *Session) visibleTo(c Caller) bool { return c.Human || s.tenant == c.Tenant }

// checkLimitsLocked refuses a new session s that c's limits do not allow. m.mu is held.
func (m *Manager) checkLimitsLocked(s *Session, c Caller) error {
	l := c.Limits
	if l == nil || c.Human {
		return nil
	}
	if s.profile != "" && !l.allowsProfile(s.profile) {
		return action.New(CodeProfileNotAllowed, fmt.Sprintf("this API key may not open the profile %q", s.profile),
			"Leave profile out for a throwaway session, or ask the operator to allow the profile for this key.")
	}
	return nil
}

// checkSharesLocked enforces an API key's share of the sessions: its own bound, by default half
// the service's limit (at least one), and all keys together leave a quarter of it (at least
// one) to this machine's callers. m.mu is held.
func (m *Manager) checkSharesLocked(c Caller) error {
	l := c.Limits
	if l == nil || c.Human {
		return nil
	}
	per := l.MaxSessions
	if per <= 0 {
		per = max(1, m.o.Max/2)
	}
	n, own, keyed := 0, 0, 0
	for _, o := range m.byID {
		o.mu.Lock()
		if o.state == StateStarting || o.state == StateReady {
			if o.tenant == c.Tenant || (l.Group != "" && strings.HasPrefix(o.tenant, l.Group)) {
				n++
			}
			if o.tenant == c.Tenant {
				own++
			}
			if o.tenant != "" {
				keyed++
			}
		}
		o.mu.Unlock()
	}
	if n >= per && l.Group != "" && c.Tenant != "" {
		// A front's tenants share its key's bound; one is not told what the others run.
		return action.New(CodeLimit, fmt.Sprintf("the sessions this front may run here are all in use (%d of them are yours)", own),
			`Close one of yours with session(action="close", session=…), or reuse one you hold.`)
	}
	if n >= per {
		return action.New(CodeLimit, fmt.Sprintf("this API key may run %d session(s) at once, and %d are open", per, n),
			`Close one of yours with session(action="close", session=…), or reuse one you hold.`)
	}
	if reserve := localReserve(m.o.Max); c.Tenant != "" && keyed >= m.o.Max-reserve {
		return action.New(CodeLimit, "API keys run as many sessions as they may; the rest are kept for the service's own machine",
			`Close one of yours with session(action="close", session=…), or reuse one you hold.`)
	}
	return nil
}

// localReserve is how many of max sessions API keys leave to this machine's callers.
func localReserve(n int) int {
	if n < 2 {
		return 0
	}
	return max(1, n/4)
}

// IsDefaultName reports whether name is a caller's implicit session name ("default",
// "default-2" …), which a call creates on demand.
func IsDefaultName(name string) bool { return isDefaultName(name) }
