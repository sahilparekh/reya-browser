package session

import (
	"strings"
	"testing"
	"time"
)

// keyCaller is a caller signed in with an API key.
func keyCaller(owner, tenant string, l *Limits) (Caller, *Conn) {
	c, conn := caller(owner)
	c.Tenant, c.Limits = tenant, l
	return c, conn
}

// A session made under one API key does not exist for callers of another key, nor for this
// machine's callers: every entry point that takes a session reference says it is not found, lists
// leave it out, and an unnamed call never lands on it. An operator sees it.
func TestTenantsDoNotSeeEachOther(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PrivateReads = false })
	a, _ := keyCaller("api:aaaa:a:1:1", "aaaaaaaaaaaaaaaa", nil)
	b, _ := keyCaller("api:bbbb:b:1:2", "bbbbbbbbbbbbbbbb", nil)
	local, _ := caller("mcp:local:1:3")
	op := Caller{Owner: "dashboard", Human: true}

	sa := h.create(t, a, Config{Name: "alpha"})
	if _, _, err := h.m.Release(ctxT(t), a, "alpha", false); err != nil {
		t.Fatal(err) // unleased: only the tenant keeps others out now
	}
	for _, other := range []Caller{b, local} {
		for _, ref := range []string{sa.ID(), "alpha", "ALPHA"} {
			_, _, err := h.m.Resolve(ctxT(t), other, ref)
			wantCode(t, err, CodeNotFound)
			_, err = h.m.Use(ctxT(t), other, ref, Drive, nil)
			wantCode(t, err, CodeNotFound)
			_, err = h.m.Use(ctxT(t), other, ref, Read, nil)
			wantCode(t, err, CodeNotFound)
			_, _, err = h.m.Get(ctxT(t), other, ref)
			wantCode(t, err, CodeNotFound)
			_, err = h.m.CanRead(other, ref)
			wantCode(t, err, CodeNotFound)
			_, _, err = h.m.Release(ctxT(t), other, ref, false)
			wantCode(t, err, CodeNotFound)
			_, _, err = h.m.Renew(ctxT(t), other, ref, time.Minute)
			wantCode(t, err, CodeNotFound)
			_, _, err = h.m.Pause(ctxT(t), other, ref, PauseRequest{})
			wantCode(t, err, CodeNotFound)
			_, err = h.m.Resume(ctxT(t), other, ref)
			wantCode(t, err, CodeNotFound)
			_, err = h.m.Cancel(ctxT(t), other, ref)
			wantCode(t, err, CodeNotFound)
			_, _, err = h.m.Close(ctxT(t), other, ref, false)
			wantCode(t, err, CodeNotFound)
		}
		for _, i := range h.m.List(other).Sessions {
			if i.ID == sa.ID() {
				t.Fatalf("%s lists another tenant's session", other.Owner)
			}
		}
	}
	// Names are one namespace: the name is taken, but nothing about its holder is told.
	_, _, err := h.m.Create(ctxT(t), b, Config{Name: "alpha"})
	wantCode(t, err, CodeExists)

	// The operator sees and may close it; its info names the key.
	found := false
	for _, i := range h.m.List(op).Sessions {
		if i.ID == sa.ID() {
			found = true
			if i.Key != a.Tenant {
				t.Errorf("info key %q, want %q", i.Key, a.Tenant)
			}
		}
	}
	if !found {
		t.Fatal("the operator does not see a key's session")
	}
	// The key itself still has it.
	if _, _, err := h.m.Resolve(ctxT(t), a, "alpha"); err != nil {
		t.Fatalf("own session: %v", err)
	}
}

// An unnamed call of one tenant never takes another tenant's default session, even one nobody
// holds, and the notice does not name its holder.
func TestTenantUnnamedDefaults(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := keyCaller("api:aaaa:a:1:1", "aaaaaaaaaaaaaaaa", nil)
	b, _ := keyCaller("api:bbbb:b:1:2", "bbbbbbbbbbbbbbbb", nil)
	sa, _, err := h.m.Resolve(ctxT(t), a, "")
	if err != nil || sa.Name() != DefaultName {
		t.Fatalf("a: %v %v", sa, err)
	}
	if _, _, err := h.m.Release(ctxT(t), a, DefaultName, false); err != nil {
		t.Fatal(err)
	}
	sb, notes, err := h.m.Resolve(ctxT(t), b, "")
	if err != nil {
		t.Fatal(err)
	}
	if sb == sa || sb.Name() == DefaultName {
		t.Fatalf("b got a's default (%s)", sb.Name())
	}
	for _, n := range notes {
		if strings.Contains(n.Text, a.Owner) {
			t.Fatalf("notice names another tenant's owner: %q", n.Text)
		}
	}
	// Asking for the name "default" explicitly does not reach it either.
	_, _, err = h.m.Resolve(ctxT(t), b, DefaultName)
	wantCode(t, err, CodeNotFound)
}

// A key's limits: its own session count, and only the profiles it is allowed.
func TestTenantLimits(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 4 })
	l := &Limits{MaxSessions: 1, Profiles: []string{"work"}}
	a, _ := keyCaller("api:aaaa:a:1:1", "aaaaaaaaaaaaaaaa", l)
	b, _ := keyCaller("api:bbbb:b:1:2", "bbbbbbbbbbbbbbbb", &Limits{MaxSessions: 3})

	h.create(t, a, Config{Name: "one"})
	_, _, err := h.m.Create(ctxT(t), a, Config{Name: "two"})
	wantCode(t, err, CodeLimit)
	if !strings.Contains(err.Error(), "this API key may run 1") {
		t.Errorf("limit message: %v", err)
	}
	// Another key is not counted against it.
	h.create(t, b, Config{Name: "b1"})
	if _, _, err := h.m.Close(ctxT(t), a, "one", false); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.m.Create(ctxT(t), a, Config{Name: "p", Profile: "other", CreateProfile: true})
	wantCode(t, err, CodeProfileNotAllowed)
	h.create(t, a, Config{Name: "w", Profile: "work", CreateProfile: true})
	// An empty profile list allows throwaway sessions only.
	_, _, err = h.m.Create(ctxT(t), b, Config{Name: "b2", Profile: "work", CreateProfile: true})
	wantCode(t, err, CodeProfileNotAllowed)

	// At the service's limit, the error does not name, or count, another tenant's sessions.
	local, _ := caller("mcp:local:1:3")
	h.create(t, local, Config{Name: "l1"})
	h.create(t, local, Config{Name: "l2"})
	_, _, err = h.m.Create(ctxT(t), b, Config{Name: "b3"})
	wantCode(t, err, CodeLimit)
	for _, leak := range []string{"\"w\"", " w ", a.Owner, local.Owner, "l1", "l2", "other"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("limit error names %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "b1") {
		t.Errorf("limit error: %v", err)
	}
}

// Without its own bound a key may run half the service's sessions, and keys together leave a
// quarter of them to this machine's callers.
func TestTenantShares(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 4 })
	a, _ := keyCaller("api:aaaa:a:1:1", "aaaaaaaaaaaaaaaa", &Limits{})
	h.create(t, a, Config{Name: "a1"})
	h.create(t, a, Config{Name: "a2"})
	_, _, err := h.m.Create(ctxT(t), a, Config{Name: "a3"})
	wantCode(t, err, CodeLimit)
	if !strings.Contains(err.Error(), "may run 2") {
		t.Errorf("default share: %v", err)
	}
	b, _ := keyCaller("api:bbbb:b:1:2", "bbbbbbbbbbbbbbbb", &Limits{MaxSessions: 4})
	h.create(t, b, Config{Name: "b1"})
	_, _, err = h.m.Create(ctxT(t), b, Config{Name: "b2"})
	wantCode(t, err, CodeLimit)
	if !strings.Contains(err.Error(), "kept for the service's own machine") {
		t.Errorf("reserve: %v", err)
	}
	local, _ := caller("mcp:local:1:3")
	h.create(t, local, Config{Name: "mine"})
}

// At the limit, a key evicts only its own idle sessions, and this machine's callers only theirs.
func TestTenantEvictsOwnOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 2 })
	local := Caller{Owner: "cli:local"}
	mine := h.create(t, local, Config{Name: "mine", LeaseTTL: time.Minute})
	// Leases held by time alone, like a CLI command's, so idle sessions can be evicted.
	a := Caller{Owner: "api:aaaa:a:1:1", Tenant: "aaaaaaaaaaaaaaaa", Limits: &Limits{MaxSessions: 2}}
	old := h.create(t, a, Config{Name: "old", LeaseTTL: time.Minute})
	h.clock.Advance(3 * time.Minute)
	// The key's create evicts its own idle session, not this machine's older one.
	h.create(t, a, Config{Name: "new"})
	if d := h.event(t, EventClosed, old.ID()); d["reason"] != ReasonEvicted {
		t.Fatalf("the key's own idle session was not evicted: %v", d)
	}
	// This machine's caller evicts its own idle session, never the key's.
	h.clock.Advance(3 * time.Minute)
	other := Caller{Owner: "cli:other"}
	h.create(t, other, Config{Name: "x"})
	if d := h.event(t, EventClosed, mine.ID()); d["reason"] != ReasonEvicted {
		t.Fatalf("this machine's idle session was not the one evicted: %v", d)
	}
	if _, _, err := h.m.Resolve(ctxT(t), a, "new"); err != nil {
		t.Fatalf("the key's session: %v", err)
	}
	// With only the key's idle session left to evict, a local create is refused.
	h.clock.Advance(3 * time.Minute)
	_, _, err := h.m.Create(ctxT(t), Caller{Owner: "cli:third"}, Config{Name: "y"})
	wantCode(t, err, CodeLimit)
}

// With no tenant anywhere, nothing changes: a caller without a tenant sees every session of
// other callers without one.
func TestNoTenantUnchanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PrivateReads = false })
	a, _ := caller("mcp:a:1:1")
	b, _ := caller("mcp:b:2:1")
	s := h.create(t, a, Config{Name: "x"})
	if _, err := h.m.CanRead(b, s.ID()); err != nil {
		t.Fatal(err)
	}
	if len(h.m.List(b).Sessions) != 1 {
		t.Fatal("list changed")
	}
}
