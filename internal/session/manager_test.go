package session

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

func TestCreateGetListClose(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a:1:1")
	s, notices, err := h.m.Create(ctxT(t), a, Config{Name: "gh"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasNotice(notices, EventCreated, "gh") {
		t.Errorf("notices = %+v", notices)
	}
	if !strings.HasPrefix(s.ID(), "s_") || len(s.ID()) != 8 || s.Name() != "gh" {
		t.Fatalf("id %q name %q", s.ID(), s.Name())
	}
	ephem := filepath.Join(h.o.EphemeralRoot, s.ID())
	if !present(filepath.Join(ephem, profile.UserDataDir)) || !present(filepath.Join(ephem, profile.LockFile)) {
		t.Fatal("no throwaway profile directory")
	}
	if !profile.LockHeld(filepath.Join(ephem, profile.LockFile)) {
		t.Error("the throwaway profile is not locked")
	}
	if !present(filepath.Join(h.o.DownloadsRoot, "gh")) {
		t.Error("no download directory")
	}
	h.event(t, EventCreated, s.ID())
	h.event(t, EventReady, s.ID())

	info, _, err := h.m.Get(ctxT(t), a, "gh")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != StateReady || info.PID <= 0 || !info.Ephemeral || info.Engine != "chrome" || !info.Headless ||
		info.Lease == nil || info.Lease.Owner != a.Owner || !info.Lease.OwnerAlive || info.Lease.Via != ViaConnection ||
		info.EngineVersion == "" {
		t.Fatalf("info = %+v lease %+v", info, info.Lease)
	}
	// Get with no session is the caller's current one.
	if cur, _, err := h.m.Get(ctxT(t), a, ""); err != nil || cur.ID != s.ID() {
		t.Fatalf("current = %+v, %v", cur, err)
	}
	if byID, _, err := h.m.Get(ctxT(t), a, s.ID()); err != nil || byID.Name != "gh" {
		t.Fatalf("by id = %+v, %v", byID, err)
	}
	l := h.m.List(Caller{Owner: "cli:test"})
	if l.Running != 1 || l.Limit != DefaultMax || len(l.Sessions) != 1 {
		t.Fatalf("list = %+v", l)
	}

	_, _, err = h.m.Create(ctxT(t), a, Config{Name: "gh"})
	wantCode(t, err, CodeExists)
	_, _, err = h.m.Create(ctxT(t), a, Config{Name: s.ID()})
	wantCode(t, err, CodeNameInvalid)

	res, _, err := h.m.Close(ctxT(t), a, "", false)
	if err != nil || res.Closed != s.ID() || res.Reason != ReasonRequested {
		t.Fatalf("close = %+v, %v", res, err)
	}
	if d := h.event(t, EventClosed, s.ID()); d["reason"] != ReasonRequested {
		t.Errorf("closed event = %v", d)
	}
	if present(ephem) {
		t.Errorf("the throwaway profile directory is still there (closes not confirmed: %q)", h.closeFailures())
	}
	select {
	case <-s.Done():
	default:
		t.Error("Done not closed")
	}
	_, _, err = h.m.Get(ctxT(t), a, "gh")
	wantCode(t, err, CodeNotFound)
	_, err = s.Do(ctxT(t), a, Drive, nil)
	wantCode(t, err, CodeNotFound)
	if l := h.m.List(Caller{Owner: "cli:test"}); l.Running != 0 || len(l.Sessions) != 0 {
		t.Fatalf("list after close = %+v", l)
	}
}

func TestCreateValidatesConfig(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	for _, cfg := range []Config{
		{Name: "a/b"}, {Name: "../x"}, {Name: "s_abcdef"}, {Name: strings.Repeat("x", 65)},
		{Engine: "firefox"}, {Viewport: &Viewport{Width: 10, Height: 10}}, {LeaseTTL: -1},
		{Profile: "../work"}, {Profile: "ephemeral"},
		{DownloadDir: "/etc"}, {DownloadDir: "relative"},
	} {
		if _, _, err := h.m.Create(ctxT(t), a, cfg); err == nil {
			t.Errorf("Create(%+v) succeeded", cfg)
		}
	}
	_, _, err := h.m.Create(ctxT(t), a, Config{Profile: "missing"})
	wantCode(t, err, profile.CodeNotFound)
	_, _, err = h.m.Create(ctxT(t), Caller{}, Config{})
	wantCode(t, err, CodeConfigInvalid)
	if l := h.m.List(Caller{Owner: "cli:test"}); len(l.Sessions) != 0 {
		t.Fatalf("failed creates left sessions: %+v", l)
	}
	entries, _ := os.ReadDir(h.o.EphemeralRoot)
	if len(entries) != 0 {
		t.Fatalf("failed creates left directories: %v", entries)
	}
}

func TestLimitRefusesWhenEverySessionIsHeld(t *testing.T) {
	t.Parallel()
	var resolves atomic.Int32
	h := newHarness(t, func(o *Options) {
		inner := o.Resolve
		o.Resolve = func(ctx context.Context, engine string) (browser.Binary, error) {
			resolves.Add(1)
			return inner(ctx, engine)
		}
	})
	for i := range DefaultMax {
		c, _ := caller("owner" + string(rune('a'+i)))
		h.create(t, c, Config{})
	}
	e, _ := caller("late")
	h.clock.Advance(time.Hour)
	before := resolves.Load()
	start := time.Now()
	_, _, err := h.m.Create(ctxT(t), e, Config{})
	// The refusal comes before any launch work; the time bound only catches a hang.
	if resolves.Load() != before {
		t.Error("the refused create started a launch")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("refusal took %s", took)
	}
	wantCode(t, err, CodeLimit)
	for i := range DefaultMax {
		if !strings.Contains(err.Error(), "owner"+string(rune('a'+i))) {
			t.Errorf("holder %d not named: %v", i, err)
		}
	}
}

func TestLimitEvictsLeastRecentlyUsedIdleSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 2 })
	// a's lease is TTL-only and will lapse; b holds a live connection.
	a := Caller{Owner: "cli:a"}
	b, _ := caller("mcp:b")
	old := h.create(t, a, Config{Name: "old", LeaseTTL: time.Minute})
	h.clock.Advance(30 * time.Second)
	h.create(t, b, Config{Name: "held"})
	h.clock.Advance(3 * time.Minute)

	c, _ := caller("mcp:c")
	if _, _, err := h.m.Create(ctxT(t), c, Config{Name: "new"}); err != nil {
		t.Fatalf("create at the limit: %v", err)
	}
	if d := h.event(t, EventClosed, old.ID()); d["reason"] != ReasonEvicted {
		t.Fatalf("closed = %v", d)
	}
	ns := h.m.TakeNotices(a.Owner)
	if !hasNotice(ns, EventClosed, "evicted") {
		t.Fatalf("a's notices = %+v", ns)
	}
	if l := h.m.List(Caller{Owner: "cli:test"}); l.Running != 2 {
		t.Fatalf("list = %+v", l)
	}

	// Recently used sessions are not evicted even when unleased.
	if _, _, err := h.m.Release(ctxT(t), c, "new", false); err != nil {
		t.Fatal(err)
	}
	_, _, err := h.m.Create(ctxT(t), a, Config{Name: "another"})
	wantCode(t, err, CodeLimit)
}

func TestUnnamedCallsGetTheirOwnDefault(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, aConn := caller("mcp:a:1:1")
	b, _ := caller("mcp:b:2:1")
	c, _ := caller("mcp:c:3:1")

	sa, na, err := h.m.Resolve(ctxT(t), a, "")
	if err != nil {
		t.Fatal(err)
	}
	if sa.Name() != DefaultName || !hasNotice(na, EventCreated, DefaultName) {
		t.Fatalf("a got %q, %+v", sa.Name(), na)
	}
	sb, nb, err := h.m.Resolve(ctxT(t), b, "")
	if err != nil {
		t.Fatal(err)
	}
	if sb.Name() != "default-2" || !hasNotice(nb, EventCreated, a.Owner) {
		t.Fatalf("b got %q, %+v", sb.Name(), nb)
	}
	sc, _, err := h.m.Resolve(ctxT(t), c, "")
	if err != nil || sc.Name() != "default-3" {
		t.Fatalf("c got %v, %v", sc, err)
	}
	// a's session is untouched and still a's.
	if h.leaseOwner(sa) != a.Owner {
		t.Fatal("default changed hands")
	}
	// Unnamed calls keep going to the caller's own session.
	for _, x := range []struct {
		c    Caller
		want *Session
	}{{a, sa}, {b, sb}, {c, sc}} {
		got, _, err := h.m.Resolve(ctxT(t), x.c, "")
		if err != nil || got != x.want {
			t.Fatalf("%s resolved to %v, %v", x.c.Owner, got, err)
		}
	}
	// Naming another owner's session is allowed to resolve, but driving it is refused.
	_, err = h.drive(t, b, DefaultName)
	wantCode(t, err, CodeLeased)

	// Once a's connection closes, a newcomer gets "default" back.
	aConn.Close()
	h.event(t, EventLeaseRelease, sa.ID())
	d, _ := caller("mcp:d:4:1")
	sd, _, err := h.m.Resolve(ctxT(t), d, "")
	if err != nil || sd != sa {
		t.Fatalf("d got %v, %v", sd, err)
	}
	if _, err := sd.Do(ctxT(t), d, Drive, nil); err != nil || h.leaseOwner(sa) != d.Owner {
		t.Fatalf("d could not take the abandoned default: %v", err)
	}
}

func TestUnnamedCallsNeverLandOnAProfileSessionOfAnother(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	gh := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	// a also owns a session called "default" on its signed-in profile, then lets it go.
	h.create(t, a, Config{Name: DefaultName, Profile: "acct", CreateProfile: true})
	if _, _, err := h.m.Release(ctxT(t), a, DefaultName, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.Release(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	s, _, err := h.m.Resolve(ctxT(t), b, "")
	if err != nil {
		t.Fatal(err)
	}
	if s == gh || s.Profile() != "" || s.Name() != "default-2" {
		t.Fatalf("b's unnamed call resolved to %q (profile %q)", s.Name(), s.Profile())
	}
	// a still gets its own last session.
	if s, _, err := h.m.Resolve(ctxT(t), a, ""); err != nil || s.Name() != DefaultName {
		t.Fatalf("a resolved to %v, %v", s, err)
	}
}

func TestResolveByName(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	_, _, err := h.m.Resolve(ctxT(t), a, "nope")
	wantCode(t, err, CodeNotFound)
	s, _, err := h.m.Resolve(ctxT(t), a, "default-7")
	if err != nil || s.Name() != "default-7" {
		t.Fatalf("default-7: %v, %v", s, err)
	}
	for _, n := range []string{"default-0", "default-07", "default-x", "default-"} {
		_, _, err := h.m.Resolve(ctxT(t), a, n)
		wantCode(t, err, CodeNotFound)
	}
}

func TestConcurrentUnnamedCalls(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	owners := []string{"mcp:a", "mcp:b", "mcp:c"}
	got := make([][]*Session, len(owners))
	var gotMu sync.Mutex
	var wg sync.WaitGroup
	for i, o := range owners {
		c, _ := caller(o)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, _, err := h.m.Resolve(ctxT(t), c, "")
				if err != nil {
					t.Errorf("%s: %v", o, err)
					return
				}
				if _, err := s.Do(ctxT(t), c, Drive, nil); err != nil {
					t.Errorf("%s drive: %v", o, err)
				}
				gotMu.Lock()
				got[i] = append(got[i], s)
				gotMu.Unlock()
			}()
		}
	}
	wg.Wait()
	seen := map[*Session]string{}
	for i, ss := range got {
		for _, s := range ss {
			if prev, ok := seen[s]; ok && prev != owners[i] {
				t.Fatalf("session %s was given to %s and %s", s.Name(), prev, owners[i])
			}
			seen[s] = owners[i]
		}
	}
}

func TestLeasedSessionRefusesOthers(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	s := h.create(t, a, Config{Name: "gh"})
	h.clock.Advance(12 * time.Second)

	_, err := h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	for _, want := range []string{"mcp:a", "connection", "12s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
	_, _, err = h.m.Close(ctxT(t), b, "gh", false)
	wantCode(t, err, CodeLeased)
	_, _, err = h.m.Release(ctxT(t), b, "gh", false)
	wantCode(t, err, CodeLeased)
	_, _, err = h.m.Renew(ctxT(t), b, "gh", 0)
	wantCode(t, err, CodeLeased)

	// Reads are open by default, but cookies are credentials.
	if _, err := h.m.Use(ctxT(t), b, "gh", Read, nil); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, _, err := h.m.Get(ctxT(t), b, "gh"); err != nil {
		t.Fatalf("get: %v", err)
	}
	_, err = h.m.Use(ctxT(t), b, "gh", Credentials, nil)
	wantCode(t, err, CodeLeased)
	if h.leaseOwner(s) != a.Owner || s.State() != StateReady {
		t.Fatal("a's session changed")
	}
}

func TestPrivateReads(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PrivateReads = true })
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	h.create(t, a, Config{Name: "gh"})
	_, err := h.m.Use(ctxT(t), b, "gh", Read, nil)
	wantCode(t, err, CodeLeased)
	_, _, err = h.m.Get(ctxT(t), b, "gh")
	wantCode(t, err, CodeLeased)
	if _, err := h.m.Use(ctxT(t), a, "gh", Read, nil); err != nil {
		t.Fatalf("owner read: %v", err)
	}
}

// CanRead applies the private-reads rule like Get but leaves notices and leases alone, so a
// stream can ask it before every event.
func TestCanReadHasNoSideEffects(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PrivateReads = true })
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	s := h.create(t, a, Config{Name: "gh"})
	h.m.notify(a.Owner, Notice{Type: "test.pending", Text: "kept"})
	s.mu.Lock()
	expires := s.lease.ExpiresAt
	s.mu.Unlock()
	// Time moves on, so a renewal would move the expiry.
	h.clock.Advance(time.Second)

	if _, err := h.m.CanRead(b, "gh"); err == nil {
		t.Fatal("another caller may read a leased session under private reads")
	} else {
		wantCode(t, err, CodeLeased)
	}
	info, err := h.m.CanRead(a, s.ID())
	if err != nil || info.Name != "gh" {
		t.Fatalf("owner: %+v %v", info, err)
	}
	if _, err := h.m.CanRead(a, "nope"); err == nil {
		t.Fatal("unknown session read")
	} else {
		wantCode(t, err, CodeNotFound)
	}
	if _, err := h.m.CanRead(a, ""); err == nil {
		t.Fatal("an empty reference fell back to the current session")
	}
	s.mu.Lock()
	renewed := !s.lease.ExpiresAt.Equal(expires)
	s.mu.Unlock()
	if renewed {
		t.Error("CanRead renewed the owner's lease")
	}
	if !hasNotice(h.m.TakeNotices(a.Owner), "test.pending", "kept") {
		t.Error("CanRead consumed the owner's notices")
	}
}

// deadConn reports itself closed but never fires Done, so the lease is still in place when
// the next caller arrives.
type deadConn struct{}

func (deadConn) Alive() bool           { return false }
func (deadConn) Done() <-chan struct{} { return nil }

func TestReclaimWhenConnectionClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "mcp:a"}
	s := h.create(t, a, Config{Name: "gh"})
	s.mu.Lock()
	s.lease.Conn = deadConn{}
	s.mu.Unlock()

	b, _ := caller("mcp:b")
	ns, err := h.drive(t, b, "gh")
	if err != nil {
		t.Fatal(err)
	}
	if h.leaseOwner(s) != b.Owner || !hasNotice(ns, EventLeaseReclaim, a.Owner) {
		t.Fatalf("owner %q notices %+v", h.leaseOwner(s), ns)
	}
	if d := h.event(t, EventLeaseReclaim, s.ID()); d["why"] != WhyConnClosed || d["previous_owner"] != a.Owner {
		t.Fatalf("event = %v", d)
	}
	if !hasNotice(h.m.TakeNotices(a.Owner), EventLeaseReclaim, b.Owner) {
		t.Fatal("a was not told")
	}
}

func TestConnectionCloseReleasesLeaseButKeepsSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, conn := caller("mcp:a")
	s := h.create(t, a, Config{Name: "gh"})
	conn.Close()
	if d := h.event(t, EventLeaseRelease, s.ID()); d["reason"] != ReasonOwnerGone {
		t.Fatalf("event = %v", d)
	}
	if h.leaseOwner(s) != "" || s.State() != StateReady {
		t.Fatalf("lease %q state %s", h.leaseOwner(s), s.State())
	}
	b, _ := caller("mcp:b")
	if _, err := h.drive(t, b, "gh"); err != nil || h.leaseOwner(s) != b.Owner {
		t.Fatalf("b: %v", err)
	}
}

func TestReclaimWhenOwnerPIDDies(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	cmd := startSleeper(t)
	a := Caller{Owner: "api:a", PID: cmd.Process.Pid}
	s := h.create(t, a, Config{Name: "gh"})
	b, _ := caller("mcp:b")
	_, err := h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	if !strings.Contains(err.Error(), "pid") {
		t.Errorf("message = %v", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if _, err := h.drive(t, b, "gh"); err != nil {
		t.Fatal(err)
	}
	if d := h.event(t, EventLeaseReclaim, s.ID()); d["why"] != WhyPIDDead {
		t.Fatalf("event = %v", d)
	}
}

func TestReclaimAtTTLExpiry(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh"})
	b := Caller{Owner: "cli:b"}
	h.clock.Advance(DefaultLeaseTTL - time.Second)
	_, err := h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	if !strings.Contains(err.Error(), "ttl") {
		t.Errorf("message = %v", err)
	}
	h.clock.Advance(2 * time.Second)
	if _, err := h.drive(t, b, "gh"); err != nil {
		t.Fatal(err)
	}
	if d := h.event(t, EventLeaseReclaim, s.ID()); d["why"] != WhyTTL {
		t.Fatalf("event = %v", d)
	}
	// Every call by the owner renews: b keeps it past the original expiry.
	h.clock.Advance(DefaultLeaseTTL - time.Second)
	if _, err := h.m.Use(ctxT(t), b, "gh", Read, nil); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(DefaultLeaseTTL - time.Second)
	_, err = h.drive(t, a, "gh")
	wantCode(t, err, CodeLeased)
}

func TestForcedReleaseNeedsAHuman(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	s := h.create(t, a, Config{Name: "gh"})
	b, _ := caller("mcp:b")
	_, _, err := h.m.Release(ctxT(t), b, "gh", true)
	wantCode(t, err, CodeLeased)
	if !strings.Contains(err.Error(), "DELETE /v1/sessions/gh?force=true") {
		t.Errorf("hint = %v", err)
	}
	_, _, err = h.m.Close(ctxT(t), b, "gh", true)
	wantCode(t, err, CodeLeased)

	human := Caller{Owner: "cli:501", Human: true}
	res, _, err := h.m.Release(ctxT(t), human, "gh", true)
	if err != nil || res.Lease != nil {
		t.Fatalf("human release: %+v, %v", res, err)
	}
	if d := h.event(t, EventLeaseRelease, s.ID()); d["owner"] != a.Owner || d["reason"] != "forced" {
		t.Fatalf("event = %v", d)
	}
	_, ns, err := h.m.Resolve(ctxT(t), a, "gh")
	if err != nil || !hasNotice(ns, EventLeaseRelease, human.Owner) {
		t.Fatalf("a's next call: %+v, %v", ns, err)
	}
	if s.State() != StateReady {
		t.Fatal("release closed the session")
	}
}

func TestAgentForceOption(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.AgentForce = true })
	a, _ := caller("mcp:a")
	h.create(t, a, Config{Name: "gh"})
	b, _ := caller("mcp:b")
	if _, _, err := h.m.Close(ctxT(t), b, "gh", true); err != nil {
		t.Fatalf("forced close with agent force: %v", err)
	}
}

func TestTakeoverWaitsForTheRunningCommand(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh"})
	inside := make(chan struct{})
	finish := make(chan struct{})
	var aDone, bSawADone sync.WaitGroup
	aDone.Add(1)
	var finished bool
	var mu sync.Mutex
	go func() {
		defer aDone.Done()
		_, err := h.m.Use(ctxT(t), a, "gh", Drive, func(context.Context, *Session, *supervisor.Instance) error {
			close(inside)
			<-finish
			mu.Lock()
			finished = true
			mu.Unlock()
			return nil
		})
		if err != nil {
			t.Errorf("a: %v", err)
		}
	}()
	<-inside
	h.clock.Advance(DefaultLeaseTTL + time.Minute) // a's lease has lapsed meanwhile
	b := Caller{Owner: "cli:b"}
	bWaits := make(chan struct{})
	var once sync.Once
	s.waitHook = func() { once.Do(func() { close(bWaits) }) }
	bSawADone.Add(1)
	go func() {
		defer bSawADone.Done()
		_, err := h.m.Use(ctxT(t), b, "gh", Drive, func(context.Context, *Session, *supervisor.Instance) error {
			mu.Lock()
			defer mu.Unlock()
			if !finished {
				t.Error("b ran while a's command was still running")
			}
			return nil
		})
		if err != nil {
			t.Errorf("b: %v", err)
		}
	}()
	select {
	case <-bWaits:
	case <-time.After(10 * time.Second):
		t.Fatal("b never waited for the command slot")
	}
	if got := h.leaseOwner(s); got != a.Owner {
		t.Fatalf("the lease moved to %q before a's command finished", got)
	}
	close(finish)
	aDone.Wait()
	bSawADone.Wait()
	if h.leaseOwner(s) != b.Owner {
		t.Fatal("b did not reclaim")
	}
}

func TestPauseFreezesTheLease(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh"})
	release := s.Hold(HoldPaused)
	h.clock.Advance(3 * DefaultLeaseTTL)
	b := Caller{Owner: "cli:b"}
	_, err := h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	if !strings.Contains(err.Error(), ViaPaused) {
		t.Errorf("message = %v", err)
	}
	release()
	release()
	// The TTL resumes with what was left: almost all of it.
	h.clock.Advance(DefaultLeaseTTL - time.Minute)
	_, err = h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	h.clock.Advance(2 * time.Minute)
	if _, err := h.drive(t, b, "gh"); err != nil {
		t.Fatal(err)
	}
}

func TestRenew(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh"})
	li, _, err := h.m.Renew(ctxT(t), a, "gh", time.Hour)
	if err != nil || li.Owner != a.Owner || !li.ExpiresAt.Equal(h.clock.Now().Add(time.Hour)) {
		t.Fatalf("renew = %+v, %v", li, err)
	}
	h.clock.Advance(50 * time.Minute)
	b := Caller{Owner: "cli:b"}
	_, err = h.drive(t, b, "gh")
	wantCode(t, err, CodeLeased)
	if _, _, err := h.m.Release(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	li, _, err = h.m.Renew(ctxT(t), b, "gh", 0)
	if err != nil || li.Owner != b.Owner || h.leaseOwner(s) != b.Owner {
		t.Fatalf("acquire by renew = %+v, %v", li, err)
	}
	_, _, err = h.m.Renew(ctxT(t), b, "gh", -time.Second)
	wantCode(t, err, CodeConfigInvalid)
}

func TestCrashedSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	s := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	pid := s.Info().PID
	if err := killPID(pid); err != nil {
		t.Fatal(err)
	}
	h.event(t, EventCrashed, s.ID())
	if s.State() != StateCrashed {
		t.Fatalf("state = %s", s.State())
	}
	ns, err := h.drive(t, a, "gh")
	wantCode(t, err, CodeCrashed)
	if !hasNotice(ns, EventCrashed, "gh") {
		t.Errorf("notices = %+v", ns)
	}
	// The profile was freed before the crash was announced.
	if by := h.store.InUseBy("work"); by != "" {
		t.Fatalf("profile still held by %q", by)
	}
	if i := s.Info(); i.State != StateCrashed || i.Error == "" {
		t.Fatalf("info = %+v", i)
	}
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	s2 := h.create(t, a, Config{Name: "gh", Profile: "work"})
	if s2.State() != StateReady {
		t.Fatal("relaunch on the profile failed")
	}
}

func TestProfileInUse(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	_, _, err := h.m.Create(ctxT(t), b, Config{Profile: "Work"})
	wantCode(t, err, profile.CodeInUse)
	if !strings.Contains(err.Error(), `"gh"`) || !strings.Contains(err.Error(), "mcp:a") {
		t.Errorf("message = %v", err)
	}

	// A second daemon on the same data directory.
	store2, err := profile.Open(profile.Options{Root: h.store.Root()})
	if err != nil {
		t.Fatal(err)
	}
	h2 := newHarness(t, func(o *Options) { o.Profiles = store2 })
	_, _, err = h2.m.Create(ctxT(t), b, Config{Profile: "work"})
	wantCode(t, err, profile.CodeInUse)
	if !strings.Contains(err.Error(), "another Reya Browser process") {
		t.Errorf("message = %v", err)
	}
	if l := h2.m.List(Caller{Owner: "cli:test"}); len(l.Sessions) != 0 {
		t.Fatal("a failed create left a session")
	}
}

func TestProfileOpenInAnOutsideBrowser(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	if _, err := h.store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ud, _ := h.store.UserDataDir("work")
	pid := startOutsideBrowser(t, ud)
	a, _ := caller("mcp:a")
	_, _, err := h.m.Create(ctxT(t), a, Config{Profile: "work"})
	wantCode(t, err, profile.CodeInUse)
	// Chrome on Windows does not name the lock's owner.
	if !strings.Contains(err.Error(), "profile kill") || (runtime.GOOS != "windows" && !strings.Contains(err.Error(), itoa(pid))) {
		t.Errorf("message = %v", err)
	}
	if h.store.InUseBy("work") != "" {
		t.Error("the failed create kept the profile")
	}
}

func TestProfileVersionDowngradeIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	m, _ := h.store.Meta("work")
	if profile.Major(m.EngineVersion) != 140 || m.LastSession == "" {
		t.Fatalf("meta = %+v", m)
	}
	h.m.o.Resolve = func(context.Context, string) (bin binary, err error) {
		return binary{Engine: "chrome", Path: "/nonexistent/chrome", Version: "139.0.1.2", Major: 139}, nil
	}
	_, _, err := h.m.Create(ctxT(t), a, Config{Profile: "work"})
	wantCode(t, err, profile.CodeVersionDowngrade)
}

func TestReaper(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.IdleTimeout = 2 * time.Second; o.Max = 8 })
	a := Caller{Owner: "cli:a"}
	idle := h.create(t, a, Config{Name: "idle", LeaseTTL: time.Second})
	paused := h.create(t, a, Config{Name: "paused", LeaseTTL: time.Second})
	dl := h.create(t, a, Config{Name: "dl", LeaseTTL: time.Second})
	live, _ := caller("mcp:live")
	held := h.create(t, live, Config{Name: "held"})
	gone, conn := caller("mcp:gone")
	left := h.create(t, gone, Config{Name: "left"})
	defer paused.Hold(HoldPaused)()
	defer dl.Hold(HoldDownload)()
	conn.Close()
	h.event(t, EventLeaseRelease, left.ID())

	if got := h.m.Reap(ctxT(t)); len(got) != 0 {
		t.Fatalf("reaped fresh sessions %v", got)
	}
	h.clock.Advance(3 * time.Second)
	got := h.m.Reap(ctxT(t))
	want := map[string]bool{idle.ID(): true, left.ID(): true}
	if len(got) != len(want) {
		t.Fatalf("reaped %v, want %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("reaped %s", id)
		}
	}
	if d := h.event(t, EventClosed, idle.ID()); d["reason"] != ReasonIdle {
		t.Fatalf("event = %v", d)
	}
	if present(filepath.Join(h.o.EphemeralRoot, idle.ID())) {
		t.Errorf("the reaped session's throwaway profile is still there (closes not confirmed: %q)", h.closeFailures())
	}
	for _, s := range []*Session{paused, dl, held} {
		if s.State() != StateReady {
			t.Errorf("%s was reaped", s.Name())
		}
	}
}

func TestKillProfile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	s := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	b, _ := caller("mcp:b")
	_, _, err := h.m.KillProfile(ctxT(t), b, "work")
	wantCode(t, err, CodeLeased)

	human := Caller{Owner: "cli:501", Human: true}
	res, _, err := h.m.KillProfile(ctxT(t), human, "work")
	if err != nil {
		t.Fatalf("kill: %v (%+v)", err, res)
	}
	if !res.ConfirmedGone || len(res.PIDs) == 0 || res.PIDs[0].EndedBy != profile.EndedByBrowserClose {
		t.Fatalf("result = %+v", res)
	}
	if d := h.event(t, EventClosed, s.ID()); d["reason"] != ReasonKilled {
		t.Fatalf("event = %v", d)
	}
	if !hasNotice(h.m.TakeNotices(a.Owner), EventClosed, ReasonKilled) {
		t.Error("the owner was not told")
	}
	h.create(t, a, Config{Name: "gh", Profile: "work"})
}

func TestShutdown(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	s1 := h.create(t, a, Config{Name: "one"})
	s2 := h.create(t, a, Config{Name: "two", Profile: "work", CreateProfile: true})
	h.m.Shutdown(ctxT(t))
	for _, s := range []*Session{s1, s2} {
		if s.State() != StateClosed {
			t.Errorf("%s: %s", s.Name(), s.State())
		}
	}
	_, _, err := h.m.Create(ctxT(t), a, Config{})
	wantCode(t, err, CodeShuttingDown)
	if h.store.InUseBy("work") != "" {
		t.Error("the profile is still held")
	}
}

func TestDownloadDirectory(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	inside := filepath.Join(h.o.DownloadsRoot, "mine")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	s := h.create(t, a, Config{Name: "p", Profile: "work", CreateProfile: true, DownloadDir: inside})
	real, _ := filepath.EvalSymlinks(inside)
	if got := s.Info().DownloadDir; got != real {
		t.Errorf("download dir = %q, want %q", got, real)
	}
	ud, _ := h.store.UserDataDir("work")
	prefs, err := os.ReadFile(filepath.Join(ud, "Default", "Preferences"))
	if err != nil || !strings.Contains(string(prefs), "download") {
		t.Fatalf("preferences: %s, %v", prefs, err)
	}
	outside := t.TempDir()
	link := filepath.Join(h.o.DownloadsRoot, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{outside, link, filepath.Join(h.o.DownloadsRoot, "missing"), h.o.DownloadsRoot} {
		_, _, err := h.m.Create(ctxT(t), a, Config{DownloadDir: d})
		wantCode(t, err, CodeConfigInvalid)
	}
}

// The registration hooks see a session from the moment it is listed to the moment it is not.
func TestRegisterHooks(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	live := map[string]string{}
	h := newHarness(t, func(o *Options) {
		o.OnRegister = func(id, name string) {
			mu.Lock()
			live[id] = name
			mu.Unlock()
		}
		o.OnUnregister = func(id string) {
			mu.Lock()
			delete(live, id)
			mu.Unlock()
		}
	})
	a, _ := caller("mcp:a")
	s := h.create(t, a, Config{Name: "gh"})
	mu.Lock()
	listedAtRegister := live[s.ID()] == "gh"
	mu.Unlock()
	if !listedAtRegister {
		t.Fatalf("not registered: %v", live)
	}
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(live)
		mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a closed session was not unregistered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
