package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

func running(pid int) bool {
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

// gatedResolve returns a resolver that signals entered on its first call and then waits for
// proceed; it answers with the fake browser, or with fail when set.
func gatedResolve(t *testing.T, entered, proceed chan struct{}, fail error) func(context.Context, string) (browser.Binary, error) {
	path := fakebrowser.Path(t)
	var once sync.Once
	return func(_ context.Context, engine string) (browser.Binary, error) {
		once.Do(func() {
			close(entered)
			<-proceed
		})
		if fail != nil {
			return browser.Binary{}, fail
		}
		return browser.Binary{Engine: engine, Path: path, Version: "140.0.7339.80", Major: 140}, nil
	}
}

// Regression test; the comment describes the behavior before the fix.
// Shutdown closes a session that is still starting; when its launch then fails, Create's
// cleanup closes s.done a second time and the daemon panics.
func TestReviewShutdownDuringFailingCreatePanics(t *testing.T) {
	entered, proceed := make(chan struct{}), make(chan struct{})
	h := newHarness(t, func(o *Options) { o.Resolve = gatedResolve(t, entered, proceed, errors.New("no browser")) })
	a, _ := caller("a")
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _, _ = h.m.Create(context.Background(), a, Config{Name: "x"})
	}()
	<-entered
	h.m.Shutdown(ctxT(t))
	close(proceed)
	if p := <-panicked; p != nil {
		t.Fatalf("Create panicked after Shutdown closed its starting session: %v", p)
	}
}

// Regression test; the comment describes the behavior before the fix.
// Shutdown closes a starting session (releasing its profile) without stopping its launch: the
// launch then completes, Create succeeds, and a browser runs on a profile nobody holds, after
// Shutdown returned.
func TestReviewShutdownDuringCreateLeaksBrowser(t *testing.T) {
	entered, proceed := make(chan struct{}), make(chan struct{})
	h := newHarness(t, func(o *Options) { o.Resolve = gatedResolve(t, entered, proceed, nil) })
	a, _ := caller("a")
	type result struct {
		s   *Session
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, _, err := h.m.Create(context.Background(), a, Config{Name: "x", Profile: "work", CreateProfile: true})
		done <- result{s, err}
	}()
	<-entered
	h.m.Shutdown(ctxT(t))
	close(proceed)
	r := <-done
	var sup *supervisor.Supervisor
	if r.s != nil {
		sup = r.s.Supervisor()
	}
	if sup != nil {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := sup.Close(ctx, true); err != nil {
				// The browser is ended here only to clean up: its close is not what the test checks.
				t.Logf("closing the leaked browser: %v", err)
			}
		})
	}
	if sup != nil && sup.State() == supervisor.StateRunning {
		t.Errorf("browser pid %d runs after Shutdown returned (Create err %v, session state %s, profile held by %q)",
			sup.Info().PID, r.err, r.s.State(), h.store.InUseBy("work"))
	}
	if r.err == nil {
		t.Errorf("Create succeeded on a manager that had shut down")
	}
}

// Regression test; the comment describes the behavior before the fix.
// Renew reclaims an abandoned lease without taking the command slot, so the lease moves to
// another caller while the previous owner's command is still running (the takeover rule says it
// must wait for that command).
func TestReviewRenewReclaimsDuringRunningCommand(t *testing.T) {
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "gh"})
	inside, finish := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = h.m.Use(ctxT(t), a, "gh", Drive, func(context.Context, *Session, *supervisor.Instance) error {
			close(inside)
			<-finish
			return nil
		})
	}()
	<-inside
	h.clock.Advance(DefaultLeaseTTL + time.Minute)
	b := Caller{Owner: "cli:b"}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := h.m.Renew(ctx, b, "gh", 0)
	owner := h.leaseOwner(s)
	close(finish)
	wg.Wait()
	if err == nil && owner == b.Owner {
		t.Fatal("b's renew took the lease while a's command was still running")
	}
}

// Regression test; the comment describes the behavior before the fix.
// A read of another owner's session records it as the reader's current session. Once the
// owner's connection closes (the session stays open, for example for a human finishing a
// login), the reader's unnamed calls land on it, and an unnamed close closes it: a
// persistent-profile session the reader never created or drove.
func TestReviewReadMakesAnotherOwnersSessionCurrent(t *testing.T) {
	h := newHarness(t, nil)
	a, aConn := caller("mcp:a")
	b, _ := caller("mcp:b")
	gh := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	if _, err := h.m.Use(ctxT(t), b, "gh", Read, nil); err != nil { // a supervisor agent watches
		t.Fatal(err)
	}
	aConn.Close()
	h.event(t, EventLeaseRelease, gh.ID())

	s, _, err := h.m.Resolve(ctxT(t), b, "")
	if err != nil {
		t.Fatal(err)
	}
	if s == gh {
		t.Errorf("an unnamed call of b resolved to %q, a's session on profile work", gh.Name())
	}
	if r, _, err := h.m.Close(ctxT(t), b, "", false); err == nil && r.Closed == gh.ID() {
		t.Errorf("b's unnamed close closed a's session %q", gh.Name())
	}
}

// Regression test; the comment describes the behavior before the fix.
// KillProfile refuses a non-human caller only for a lease held in this daemon. A profile in
// use by a live session of another daemon (its flock held) has that daemon's browser killed.
func TestReviewAgentKillProfileEndsAnotherDaemonsBrowser(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	other, err := profile.Open(profile.Options{Root: h.store.Root()}) // a second daemon
	if err != nil {
		t.Fatal(err)
	}
	bnd, err := other.Acquire("work", "s_zzzzzz")
	if err != nil {
		t.Fatal(err)
	}
	defer bnd.Release()
	pid := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+bnd.UserDataDir())
	agent, _ := caller("mcp:agent")
	_, _, kerr := h.m.KillProfile(ctxT(t), agent, "work")
	if !running(pid) {
		t.Fatalf("an agent's KillProfile ended pid %d, the browser of another daemon's live session (err %v)", pid, kerr)
	}
}

// Regression test; the comment describes the behavior before the fix.
// SweepOrphans ends browsers on profiles (and throwaway directories) whose lock a live process
// holds, when that process's run records are not in this daemon's run directory. The sweep
// rule is: not the browser of a live daemon holding that profile's lock.
func TestReviewSweepEndsBrowsersOfALiveLockHolder(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	other, err := profile.Open(profile.Options{Root: h.store.Root()})
	if err != nil {
		t.Fatal(err)
	}
	bnd, err := other.Acquire("work", "s_zzzzzz")
	if err != nil {
		t.Fatal(err)
	}
	defer bnd.Release()
	profPID := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+bnd.UserDataDir())

	eph := filepath.Join(h.o.EphemeralRoot, "s_eeeeee")
	if err := os.MkdirAll(filepath.Join(eph, profile.UserDataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	lk, held, err := profile.TryLock(filepath.Join(eph, profile.LockFile))
	if err != nil || held {
		t.Fatal(err, held)
	}
	defer lk.Unlock()
	ephPID := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+filepath.Join(eph, profile.UserDataDir))

	res, _ := h.m.SweepOrphans(ctxT(t))
	for name, pid := range map[string]int{"profile": profPID, "throwaway": ephPID} {
		if !running(pid) {
			t.Errorf("the sweep ended the %s browser %d although its lock is held by a live process (%+v)", name, pid, res.Browsers)
		}
	}
	if !present(eph) {
		t.Error("the sweep removed a locked throwaway directory")
	}
}

// Regression test; the comment describes the behavior before the fix.
// KillProfile picks the first session on the profile in map order. When a crashed session of
// the profile is still registered next to a live one, it may pick the crashed one: the live
// session is then killed by signal instead of closed, and ends up crashed, not closed (killed).
// For an agent, the lease check runs on the wrong session too.
func TestReviewKillProfileMayPickACrashedSession(t *testing.T) {
	for i := range 8 {
		h := newHarness(t, nil)
		a, _ := caller("mcp:a")
		old := h.create(t, a, Config{Name: "old", Profile: "work", CreateProfile: true})
		if err := killPID(old.Supervisor().Info().PID); err != nil {
			t.Fatal(err)
		}
		h.event(t, EventCrashed, old.ID())
		live := h.create(t, a, Config{Name: "live", Profile: "work"})
		human := Caller{Owner: "cli:501", Human: true}
		if _, _, err := h.m.KillProfile(ctxT(t), human, "work"); err != nil {
			t.Fatal(err)
		}
		if st := live.State(); st != StateClosed {
			t.Fatalf("attempt %d: the live session on the killed profile is %s, not closed (killed)", i, st)
		}
	}
}

// Regression test; the comment describes the behavior before the fix.
// ForceEngine is documented as human only, but the manager lets any caller switch a profile
// to another engine (the fingerprint changes).
func TestReviewAgentCanForceEngine(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Create("work", profile.CreateOptions{Engine: "chrome"}); err != nil {
		t.Fatal(err)
	}
	agent, _ := caller("mcp:agent")
	if _, _, err := h.m.Create(ctxT(t), agent, Config{Profile: "work", Engine: "cloak", ForceEngine: true}); err == nil {
		t.Fatal("a non-human caller opened a chrome profile with the cloak engine")
	}
}

// Regression test; the comment describes the behavior before the fix.
// An unleased idle session that is evicted at the limit notifies nobody: the closed notice goes
// to the lease owner only, and there is none.
func TestReviewEvictingAnUnleasedSessionNotifiesNobody(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Max = 1 })
	a, _ := caller("mcp:a")
	h.create(t, a, Config{Name: "old"})
	if _, _, err := h.m.Release(ctxT(t), a, "old", false); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(3 * time.Minute)
	c, _ := caller("mcp:c")
	if _, _, err := h.m.Create(ctxT(t), c, Config{Name: "new"}); err != nil {
		t.Fatal(err)
	}
	if !hasNotice(h.m.TakeNotices(a.Owner), EventClosed, ReasonEvicted) {
		t.Fatal("the creator of the evicted session got no session.closed notice")
	}
}

// Properties that hold.

// Credentials follow the driving rules; reads stay open; a human flag does not bypass the
// lease on a driving or credentials call; repeated close and release are harmless.
func TestReviewLeaseAccessMatrix(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")
	human := Caller{Owner: "cli:501", Human: true}
	h.create(t, a, Config{Name: "gh"})
	for _, who := range []Caller{b, human} {
		for _, acc := range []Access{Drive, Credentials} {
			_, err := h.m.Use(ctxT(t), who, "gh", acc, nil)
			wantCode(t, err, CodeLeased)
		}
		if _, err := h.m.Use(ctxT(t), who, "gh", Read, nil); err != nil {
			t.Fatalf("%s read: %v", who.Owner, err)
		}
		_, _, err := h.m.Close(ctxT(t), who, "gh", false)
		wantCode(t, err, CodeLeased)
	}
	_, _, err := h.m.Release(ctxT(t), b, "gh", true)
	wantCode(t, err, CodeLeased)
	if h.leaseOwner(h.m.lookup("gh")) != a.Owner {
		t.Fatal("the lease moved")
	}
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.m.Close(ctxT(t), a, "gh", false)
	wantCode(t, err, CodeNotFound)
}

// Unnamed calls of many owners each end on a session leased to themselves, never on another's.
func TestReviewUnnamedCallsStayIsolated(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.Max = 8 })
	owners := make([]Caller, 6)
	for i := range owners {
		owners[i], _ = caller("mcp:o" + itoa(i))
	}
	var wg sync.WaitGroup
	got := make([]*Session, len(owners))
	for i, c := range owners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.m.Use(ctxT(t), c, "", Drive, func(_ context.Context, s *Session, _ *supervisor.Instance) error {
				got[i] = s
				return nil
			})
			if err != nil {
				t.Errorf("%s: %v", c.Owner, err)
			}
		}()
	}
	wg.Wait()
	seen := map[*Session]string{}
	for i, s := range got {
		if s == nil {
			continue
		}
		if prev, ok := seen[s]; ok {
			t.Errorf("%s and %s share session %s", prev, owners[i].Owner, s.Name())
		}
		seen[s] = owners[i].Owner
		if o := h.leaseOwner(s); o != owners[i].Owner {
			t.Errorf("%s drove %s leased to %q", owners[i].Owner, s.Name(), o)
		}
		if !isDefaultName(s.Name()) {
			t.Errorf("unnamed session got name %q", s.Name())
		}
	}
}
