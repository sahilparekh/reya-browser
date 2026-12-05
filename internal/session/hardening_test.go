package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// The reaper goroutine runs on its own ticker and closes an idle, unowned session.
func TestReaperTickerRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.ReapInterval = 10 * time.Millisecond; o.IdleTimeout = time.Minute })
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "idle"})
	if _, _, err := h.m.Release(ctxT(t), a, "idle", false); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Minute)
	if d := h.event(t, EventClosed, s.ID()); d["reason"] != ReasonIdle {
		t.Fatalf("closed = %v", d)
	}
}

// Every kind of hold keeps an idle, unowned session from being reaped or evicted; releasing it
// makes the session evictable again.
func TestHoldsBlockReapAndEviction(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{HoldPaused, HoldDownload, HoldLogin} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(o *Options) { o.Max = 1; o.IdleTimeout = time.Minute })
			a := Caller{Owner: "cli:a"}
			s := h.create(t, a, Config{Name: "held"})
			if _, _, err := h.m.Release(ctxT(t), a, "held", false); err != nil {
				t.Fatal(err)
			}
			release := s.Hold(kind)
			h.clock.Advance(time.Hour)
			if got := h.m.Reap(ctxT(t)); len(got) != 0 {
				t.Fatalf("reaped a session held by %s: %v", kind, got)
			}
			c := Caller{Owner: "cli:c"}
			_, _, err := h.m.Create(ctxT(t), c, Config{Name: "new"})
			wantCode(t, err, CodeLimit)
			if !strings.Contains(err.Error(), "held: "+kind) {
				t.Errorf("limit error does not name the hold: %v", err)
			}
			if s.State() != StateReady {
				t.Fatalf("held session is %s", s.State())
			}
			release()
			if _, _, err := h.m.Create(ctxT(t), c, Config{Name: "new"}); err != nil {
				t.Fatalf("create after the hold ended: %v", err)
			}
			if d := h.event(t, EventClosed, s.ID()); d["reason"] != ReasonEvicted {
				t.Fatalf("closed = %v", d)
			}
		})
	}
}

// Lease times from a config or a renewal are capped, and the caller is told.
func TestLeaseTimeIsCapped(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s, notices, err := h.m.Create(ctxT(t), a, Config{Name: "gh", LeaseTTL: 100 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if !hasNotice(notices, EventCreated, "capped") {
		t.Errorf("notices = %+v", notices)
	}
	if li := s.Info().Lease; li == nil || !li.ExpiresAt.Equal(h.clock.Now().Add(MaxLeaseTTL)) {
		t.Errorf("lease = %+v", li)
	}
	li, _, err := h.m.Renew(ctxT(t), a, "gh", 100*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if li.Note == "" || !li.ExpiresAt.Equal(h.clock.Now().Add(MaxLeaseTTL)) {
		t.Errorf("renew = %+v", li)
	}
}

// With private reads, List hides another live owner's identity and URL.
func TestListHidesOtherOwnersWithPrivateReads(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PrivateReads = true })
	a, _ := caller("mcp:a")
	h.create(t, a, Config{Name: "gh"})
	b, _ := caller("mcp:b")
	l := h.m.List(b)
	if len(l.Sessions) != 1 || l.Sessions[0].Lease == nil {
		t.Fatalf("list = %+v", l)
	}
	if got := l.Sessions[0]; got.Lease.Owner == a.Owner || got.URL != "" {
		t.Errorf("b sees owner %q and url %q", got.Lease.Owner, got.URL)
	}
	if got := h.m.List(a).Sessions[0]; got.Lease.Owner != a.Owner {
		t.Errorf("the owner sees %q", got.Lease.Owner)
	}
}

// Session names are unique regardless of case, and found in any case.
func TestSessionNamesIgnoreCase(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "Work"})
	_, _, err := h.m.Create(ctxT(t), a, Config{Name: "work"})
	wantCode(t, err, CodeExists)
	if got := h.m.lookup("WORK"); got != s {
		t.Fatalf("lookup in another case = %v", got)
	}
	if _, _, err := h.m.Close(ctxT(t), a, "work", false); err != nil {
		t.Fatal(err)
	}
	h.create(t, a, Config{Name: "work"})
}

// A crashed session refuses a renewal, and its profile can be used again at once.
func TestCrashedSessionRefusesRenewAndFreesItsProfile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 8 })
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	sup := s.Supervisor()
	if err := killPID(sup.Info().PID); err != nil {
		t.Fatal(err)
	}
	// Wait until the supervisor has seen the browser end. The crash handling may already have
	// closed it by the time this loop looks, so closed counts too.
	deadline := time.After(15 * time.Second)
	for st := sup.State(); st != supervisor.StateCrashed && st != supervisor.StateExited && st != supervisor.StateClosed; st = sup.State() {
		select {
		case <-sup.Changed():
		case <-deadline:
			t.Fatalf("the supervisor is still %s", st)
		}
	}
	// Right after the crash is noticed, before it is announced: the new session waits for the
	// crashed one to let the profile go instead of failing with PROFILE_IN_USE.
	if _, _, err := h.m.Create(ctxT(t), a, Config{Name: "again", Profile: "work"}); err != nil {
		t.Fatalf("create on the crashed session's profile: %v", err)
	}
	if st := s.State(); st != StateCrashed {
		t.Fatalf("state = %s", st)
	}
	_, _, err := h.m.Renew(ctxT(t), a, "gh", 0)
	wantCode(t, err, CodeCrashed)
}

// Shutdown refuses new sessions.
func TestShutdownRefusesNewSessions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.m.Shutdown(ctxT(t))
	_, _, err := h.m.Create(context.Background(), Caller{Owner: "cli:a"}, Config{})
	wantCode(t, err, CodeShuttingDown)
}
