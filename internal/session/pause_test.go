package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

func (h *harness) read(t *testing.T, c Caller, ref string) error {
	t.Helper()
	_, err := h.m.Use(ctxT(t), c, ref, Read, nil)
	return err
}

func TestAgentPauseRefusesDrivingAllowsReads(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	h.create(t, a, Config{Name: "w"})
	info, created, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{Reason: "solve\nthe CAPTCHA"})
	if err != nil || !created || info.By != PauseByAgent || info.Owner != a.Owner || info.Reason != "solve the CAPTCHA" || !strings.HasPrefix(info.ID, "p_") {
		t.Fatalf("pause = %+v %v %v", info, created, err)
	}
	ev := h.event(t, EventPaused, "")
	if ev["pause_id"] != info.ID || ev["by"] != "agent" || ev["reason"] != "solve the CAPTCHA" {
		t.Errorf("event = %v", ev)
	}
	_, err = h.drive(t, a, "w")
	wantCode(t, err, CodePaused)
	if !strings.Contains(err.Error(), "paused by you") || !strings.Contains(err.Error(), `human(action="resume")`) {
		t.Errorf("own pause message = %v", err)
	}
	if err := h.read(t, a, "w"); err != nil {
		t.Errorf("a read while paused: %v", err)
	}
	if i, _, _ := h.m.Get(ctxT(t), a, "w"); i.Paused == nil || i.Paused.ID != info.ID {
		t.Errorf("info.Paused = %+v", i.Paused)
	}
	// A second pause joins the first.
	again, created, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{Reason: "other"})
	if err != nil || created || again.ID != info.ID {
		t.Errorf("second pause = %+v %v %v", again, created, err)
	}
	// Another agent cannot resume it; the one that paused can.
	b := Caller{Owner: "cli:b"}
	if _, err := h.m.Resume(ctxT(t), b, "w"); err == nil {
		t.Fatal("another agent resumed the pause")
	}
	if _, err := h.m.Resume(ctxT(t), a, "w"); err != nil {
		t.Fatal(err)
	}
	if ev := h.event(t, EventResumed, ""); ev["pause_id"] != info.ID || ev["resumed_by"] != "agent" {
		t.Errorf("resume event = %v", ev)
	}
	if _, err := h.drive(t, a, "w"); err != nil {
		t.Errorf("drive after resume: %v", err)
	}
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodeNotPaused)
}

func TestOperatorPauseOnlyOperatorResumes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	h.create(t, a, Config{Name: "w"})
	// The agent's own pause is taken over by the operator.
	if _, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	h.event(t, EventPaused, "")
	info, created, err := h.m.Pause(ctxT(t), op, "w", PauseRequest{Reason: "I'll take it", Kind: PauseTakeover})
	if err != nil || created || info.By != PauseByOperator || info.Owner != "" || info.Kind != PauseTakeover {
		t.Fatalf("operator pause = %+v %v %v", info, created, err)
	}
	if ev := h.event(t, EventPaused, ""); ev["taken_over"] != true {
		t.Errorf("take-over event = %v", ev)
	}
	ns, err := h.drive(t, a, "w")
	wantCode(t, err, CodePaused)
	for _, want := range []string{"the operator", "I'll take it", "session.resumed", "only the operator"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
	if n := append(ns, h.m.TakeNotices(a.Owner)...); !hasNotice(n, EventPaused, "operator") {
		t.Errorf("the agent was not told: %+v", n)
	}
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
	_, _, err = h.m.Close(ctxT(t), a, "w", false)
	wantCode(t, err, CodePaused)
	// The operator still reads.
	if err := h.read(t, op, "w"); err != nil {
		t.Errorf("operator read: %v", err)
	}
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}
	if n := h.m.TakeNotices(a.Owner); !hasNotice(n, EventResumed, "fresh snapshot") {
		t.Errorf("the agent was not told of the resume: %+v", n)
	}
	if _, err := h.drive(t, a, "w"); err != nil {
		t.Errorf("drive after resume: %v", err)
	}
}

func TestPrivatePauseRefusesReads(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	s := h.create(t, a, Config{Name: "w"})
	info, _, err := h.m.Pause(ctxT(t), op, s.ID(), PauseRequest{Private: true})
	if err != nil || !info.Private {
		t.Fatalf("pause = %+v %v", info, err)
	}
	err = h.read(t, a, "w")
	wantCode(t, err, CodePaused)
	if !strings.Contains(err.Error(), "hides the page") {
		t.Errorf("message = %v", err)
	}
	if _, err := h.m.CanRead(a, "w"); err == nil {
		t.Error("CanRead allowed a private pause")
	}
	if _, err := h.m.CanRead(op, "w"); err != nil {
		t.Errorf("operator CanRead: %v", err)
	}
	// The waiter of the pause still reads.
	if _, err := h.m.Use(AllowWhilePaused(ctxT(t), info.ID), a, "w", Read, nil); err != nil {
		t.Errorf("bypass read: %v", err)
	}
	// An agent cannot make a pause private.
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}
	if info, _, _ := h.m.Pause(ctxT(t), a, "w", PauseRequest{Private: true}); info.Private {
		t.Error("an agent's pause became private")
	}
}

func TestPausesPrivateOption(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.PausesPrivate = true })
	a := Caller{Owner: "cli:a"}
	h.create(t, a, Config{Name: "w"})
	if _, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, h.read(t, a, "w"), CodePaused)
}

// A pause cancels the driving call that runs, and returns only once that call has returned; the
// call fails with SESSION_PAUSED. A pause from inside the call (Leave) lets it finish.
func TestPauseStopsTheRunningDrivingCall(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	h.create(t, a, Config{Name: "w"})
	started := make(chan struct{})
	returned := make(chan error, 1)
	var endedAt time.Time
	go func() {
		_, err := h.m.Use(context.Background(), a, "w", Drive, func(ctx context.Context, _ *Session, _ *supervisor.Instance) error {
			close(started)
			<-ctx.Done()
			endedAt = time.Now()
			return ctx.Err()
		})
		returned <- err
	}()
	<-started
	if _, _, err := h.m.Pause(ctxT(t), op, "w", PauseRequest{Reason: "hands off"}); err != nil {
		t.Fatal(err)
	}
	pausedAt := time.Now()
	select {
	case err := <-returned:
		wantCode(t, err, CodePaused)
		if !strings.Contains(err.Error(), "stopped part way") || !strings.Contains(err.Error(), "hands off") {
			t.Errorf("message = %v", err)
		}
		if endedAt.After(pausedAt) {
			t.Error("Pause returned before the running call ended")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the running call was not stopped")
	}
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}

	// Leave: a pause started from inside the running call returns at once; the call's step
	// that found the wall completes, and anything it would do next sees its context ended.
	stopped := false
	_, err := h.m.Use(ctxT(t), a, "w", Drive, func(ctx context.Context, _ *Session, _ *supervisor.Instance) error {
		if _, _, err := h.m.Pause(ctx, a, "w", PauseRequest{By: PauseByAuto, Kind: PauseWall, Leave: true}); err != nil {
			return err
		}
		stopped = StoppedByPause(ctx) != nil
		return nil // the step is done; the call does nothing more
	})
	if err != nil || !stopped {
		t.Fatalf("the call that paused: err %v, later steps stopped %v", err, stopped)
	}
	// A call that tries a later step fails with SESSION_PAUSED.
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}
	_, err = h.m.Use(ctxT(t), a, "w", Drive, func(ctx context.Context, _ *Session, _ *supervisor.Instance) error {
		if _, _, err := h.m.Pause(ctx, a, "w", PauseRequest{By: PauseByAuto, Kind: PauseWall, Leave: true}); err != nil {
			return err
		}
		<-ctx.Done() // the next step
		return ctx.Err()
	})
	wantCode(t, err, CodePaused)
	p, ok := h.m.PauseOf("w")
	if !ok || p.By != PauseByAuto {
		t.Fatalf("auto pause = %+v %v", p, ok)
	}
	// The agent cannot resume the service's pause.
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
}

func TestPausedSessionIsNotReapedAndClosesCleanly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.IdleTimeout = time.Minute })
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	s := h.create(t, a, Config{Name: "w"})
	if _, _, err := h.m.Release(ctxT(t), a, "w", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.Pause(ctxT(t), op, "w", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Hour)
	if got := h.m.Reap(ctxT(t)); len(got) != 0 {
		t.Fatalf("reaped a paused session: %v", got)
	}
	if _, _, err := h.m.Close(ctxT(t), op, "w", false); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pause != nil || len(s.holds) != 0 {
		t.Errorf("a closed session kept its pause: %+v %v", s.pause, s.holds)
	}
}

// After MaxPause an agent's own pause is lifted; an operator's stays (agents are still refused)
// but no longer keeps the session from the idle policy.
func TestMaxPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.IdleTimeout = time.Minute; o.MaxPause = 2 * time.Hour })
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	h.create(t, a, Config{Name: "own"})
	h.create(t, a, Config{Name: "op"})
	for _, name := range []string{"own", "op"} {
		if _, _, err := h.m.Release(ctxT(t), a, name, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := h.m.Pause(ctxT(t), a, "own", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.Pause(ctxT(t), op, "op", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Hour)
	if got := h.m.Reap(ctxT(t)); len(got) != 0 {
		t.Fatalf("reaped before max_pause: %v", got)
	}
	h.clock.Advance(90 * time.Minute)
	got := h.m.Reap(ctxT(t))
	if len(got) != 1 {
		t.Fatalf("reaped = %v, want the operator-paused session only", got)
	}
	if ev := h.event(t, EventPauseExpired, ""); ev == nil {
		t.Fatal("no session.pause_expired")
	}
	s := h.m.Lookup("own")
	if s == nil {
		t.Fatal("the agent's session was closed")
	}
	if p, ok := s.Paused(); ok {
		t.Errorf("the agent's pause outlived max_pause: %+v", p)
	}
	if h.m.Lookup("op") != nil {
		t.Errorf("the operator-paused session was kept")
	}
}

// An operator's expired pause is not resumed: agents stay refused until the session closes.
func TestMaxPauseNeverResumesTheOperator(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.MaxPause = time.Hour })
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "api:operator", Human: true}
	h.create(t, a, Config{Name: "w"})
	if _, _, err := h.m.Pause(ctxT(t), op, "w", PauseRequest{}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Hour)
	h.m.Reap(ctxT(t))
	h.m.Reap(ctxT(t))
	_, err := h.drive(t, a, "w")
	wantCode(t, err, CodePaused)
	n := 0
	for {
		select {
		case e := <-h.sub.C():
			if e.Type == EventPauseExpired {
				n++
			}
			continue
		default:
		}
		break
	}
	if n > 1 {
		t.Errorf("pause_expired published %d times", n)
	}
}

// A sign-in's pause belongs to the service: its agent cannot resume it, may cancel it at any
// time, and may give it up (abandon) only once it was told the sign-in timed out; the page is
// cleared first, and the pause stays when that fails.
func TestLoginPauseEndsOnlyItsWays(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	other := Caller{Owner: "cli:b"}
	s := h.create(t, a, Config{Name: "w"})
	info, created, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{By: PauseByAuto, Kind: PauseLogin, Owner: a.Owner, Private: true, LoginPage: "https://idp.test/a"})
	if err != nil || !created || !info.Private || info.Owner != a.Owner {
		t.Fatalf("pause = %+v %v %v", info, created, err)
	}
	if got := s.LoginPage(info.ID); got != "https://idp.test/a" {
		t.Errorf("login page = %q", got)
	}
	if _, ok := s.LoginPause(other); ok {
		t.Error("another agent's view sees the sign-in as its own")
	}
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
	_, err = h.m.EndLogin(a, s, info.ID, LoginAbandon, nil)
	wantCode(t, err, CodePaused)
	s.LoginTimedOut(info.ID)
	_, err = h.m.EndLogin(other, s, info.ID, LoginAbandon, nil)
	wantCode(t, err, CodePaused)
	cleared := 0
	_, err = h.m.EndLogin(a, s, info.ID, LoginAbandon, func() error { cleared++; return errors.New("no page") })
	if err == nil || cleared != 1 {
		t.Fatalf("a failed clear: %v (cleared %d)", err, cleared)
	}
	if _, ok := s.Paused(); !ok {
		t.Fatal("the pause ended although the page was not cleared")
	}
	if _, err := h.m.EndLogin(a, s, info.ID, LoginAbandon, func() error { cleared++; return nil }); err != nil || cleared != 2 {
		t.Fatalf("abandon: %v", err)
	}
	if ev := h.event(t, EventResumed, ""); ev["resumed_by"] != string(PauseByAuto) || ev["cancelled"] != true {
		t.Errorf("resumed event = %v", ev)
	}
}

// A pause a person took control of in the live view is held for them: its agent can no longer
// end it or close the session, it turns private on request and stays so, and it ends the
// usual way for whoever waits on it.
func TestHeldPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	op := Caller{Owner: "dashboard", Human: true}
	s := h.create(t, a, Config{Name: "w"})
	info, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{Reason: "help"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.read(t, a, "w"); err != nil {
		t.Fatalf("a read before the hold: %v", err)
	}
	changed := s.PauseChanged()
	held, err := h.m.HoldPause("w", info.ID, true, true)
	if err != nil || held.ID != info.ID || held.Person != PersonInControl || !held.Private || held.By != PauseByAgent {
		t.Fatalf("hold = %+v %v", held, err)
	}
	select {
	case <-changed:
	default:
		t.Error("holding the pause woke no watcher")
	}
	wantCode(t, h.read(t, a, "w"), CodePaused)
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
	if !strings.Contains(err.Error(), "live view") {
		t.Errorf("resume refusal = %v", err)
	}
	_, err = h.m.Cancel(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
	_, _, err = h.m.Close(ctxT(t), a, "w", false)
	wantCode(t, err, CodePaused)

	// Letting go keeps it held and private.
	away, err := h.m.HoldPause("w", info.ID, false, false)
	if err != nil || away.Person != PersonAway || !away.Private {
		t.Fatalf("let go = %+v %v", away, err)
	}
	_, err = h.m.Resume(ctxT(t), a, "w")
	wantCode(t, err, CodePaused)
	if !strings.Contains(err.Error(), "nobody is in control") {
		t.Errorf("refusal while away = %v", err)
	}
	if _, err := h.m.HoldPause("w", "p_other", true, false); action.CodeOf(err) != CodeNotPaused {
		t.Errorf("hold of another pause: %v", err)
	}

	// The operator ends it; the session is the agent's again.
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.drive(t, a, "w"); err != nil {
		t.Errorf("drive after the resume: %v", err)
	}
	if _, err := h.m.HoldPause("w", info.ID, true, false); action.CodeOf(err) != CodeNotPaused {
		t.Errorf("hold after the end: %v", err)
	}
}

// A sign-in a person took over is not given up under them by its agent; it still ends when its
// condition holds.
func TestHeldLoginPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "w"})
	info, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{By: PauseByAuto, Kind: PauseLogin, Owner: a.Owner})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.HoldPause("w", info.ID, true, false); err != nil {
		t.Fatal(err)
	}
	_, err = h.m.EndLogin(a, s, info.ID, LoginCancel, nil)
	wantCode(t, err, CodePaused)
	s.LoginTimedOut(info.ID)
	_, err = h.m.EndLogin(a, s, info.ID, LoginAbandon, func() error { t.Error("the page was cleared under the person"); return nil })
	wantCode(t, err, CodePaused)
	if _, err := h.m.EndLogin(a, s, info.ID, LoginMet, nil); err != nil {
		t.Fatalf("the condition held: %v", err)
	}
}

// max_pause does not lift an agent's pause while a person works in it; it does once they let go.
func TestMaxPauseWaitsForThePersonInControl(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.MaxPause = time.Hour })
	a := Caller{Owner: "cli:a"}
	s := h.create(t, a, Config{Name: "w"})
	info, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.HoldPause("w", info.ID, true, false); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Hour)
	h.m.Reap(ctxT(t))
	if _, ok := s.Paused(); !ok {
		t.Fatal("max_pause lifted the pause under the person in control")
	}
	if _, err := h.m.HoldPause("w", info.ID, false, false); err != nil {
		t.Fatal(err)
	}
	h.m.Reap(ctxT(t))
	if _, ok := s.Paused(); ok {
		t.Fatal("max_pause did not lift the pause once the person let go")
	}
}
