package session

import (
	"testing"
	"time"
)

// At the service's session limit, a caller of an API key gets a slot by evicting the least
// recently used idle session, whoever's it is: a remote key closes this machine's (or another
// key's) session, which it may not even see. A session of another tenant must not be its victim.
func TestReviewKeyEvictsOtherTenantSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 1 })
	// A CLI user's session on this machine: its lease is TTL-only, like every CLI command's.
	local := Caller{Owner: "cli:local"}
	mine := h.create(t, local, Config{Name: "mine", LeaseTTL: time.Minute})
	h.clock.Advance(3 * time.Minute)

	remote, _ := keyCaller("api:bbbb:b:1:2", "bbbbbbbbbbbbbbbb", &Limits{})
	if _, _, err := h.m.Create(ctxT(t), remote, Config{Name: "theirs"}); err == nil {
		if d := h.event(t, EventClosed, mine.ID()); d["reason"] == ReasonEvicted {
			t.Fatalf("an API key's create evicted this machine's session %q", mine.Name())
		}
	}
}
