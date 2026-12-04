package session

import (
	"testing"
)

// CanRead answers like Get and List in every lease state, with private reads on and off, and
// changes nothing: the lease, its expiry and its owner stay as they were.
func TestReviewCanReadAgreesWithGetAndList(t *testing.T) {
	t.Parallel()
	for _, private := range []bool{false, true} {
		h := newHarness(t, func(o *Options) { o.PrivateReads = private })
		// No connection: the test swaps the lease's liveness itself.
		a := Caller{Owner: "mcp:a"}
		b, _ := caller("mcp:b")
		human := Caller{Owner: "human:op", Human: true}
		s := h.create(t, a, Config{Name: "gh"})

		check := func(state string, c Caller) {
			t.Helper()
			s.mu.Lock()
			var before Lease
			had := s.lease != nil
			if had {
				before = *s.lease
			}
			s.mu.Unlock()
			_, canErr := h.m.CanRead(c, s.ID())
			s.mu.Lock()
			same := (s.lease != nil) == had && (!had || (s.lease.Owner == before.Owner && s.lease.ExpiresAt.Equal(before.ExpiresAt)))
			s.mu.Unlock()
			if !same {
				t.Errorf("private=%v %s: CanRead changed the lease", private, state)
			}
			hidden := false
			for _, i := range h.m.List(c).Sessions {
				if i.ID == s.ID() && i.Lease != nil && i.Lease.Owner == hiddenOwner {
					hidden = true
				}
			}
			_, _, getErr := h.m.Get(ctxT(t), c, s.ID())
			if (canErr == nil) != (getErr == nil) {
				t.Errorf("private=%v %s: CanRead %v, Get %v", private, state, canErr, getErr)
			}
			if (canErr != nil) != hidden {
				t.Errorf("private=%v %s: CanRead %v, List hides the owner: %v", private, state, canErr, hidden)
			}
		}
		check("own lease", a)
		check("another's live lease", b)
		check("another's live lease, human caller", human)

		s.mu.Lock()
		s.lease.Conn = deadConn{}
		s.mu.Unlock()
		check("another's dead lease", b)

		if _, _, err := h.m.Release(ctxT(t), a, "gh", true); err != nil {
			t.Fatal(err)
		}
		check("unleased", b)
		check("unleased, human caller", human)
	}
}
