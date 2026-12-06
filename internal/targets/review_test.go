package targets

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

func countOn(methods []string, m string) int {
	n := 0
	for _, x := range methods {
		if x == m {
			n++
		}
	}
	return n
}

// A hook that fails with ErrSessionDetached from a call on *another* session
// (for example the opener's, or a child frame's that went away) must not
// keep the target paused: whether to resume depends on whether the target's
// own session ended, not on the hook error's type.
func TestReviewForeignDetachedErrorStillResumes(t *testing.T) {
	m, fake, _ := start(t, Options{})
	m.AddHook(Hook{Name: "uses-other-session", Priority: PriorityTabs, Run: func(context.Context, *Target) error {
		return fmt.Errorf("opener session: %w", cdp.ErrSessionDetached)
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	if n := countOn(methodsOn(fake, "S1"), "Runtime.runIfWaitingForDebugger"); n != 1 {
		t.Errorf("target with a live session resumed %d times, want 1: %v", n, methodsOn(fake, "S1"))
	}
}

// Manager.Close while a target's init pipeline runs still resumes that
// target (and turns auto-attach off), so nothing stays paused if the browser
// lives on.
func TestReviewCloseResumesTargetsBeingPrepared(t *testing.T) {
	m, fake, _ := start(t, Options{})
	entered := make(chan struct{})
	m.AddHook(Hook{Name: "slow", Priority: PriorityNetwork, Run: func(ctx context.Context, _ *Target) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	<-entered
	m.Close()
	if n := countOn(methodsOn(fake, "S1"), "Runtime.runIfWaitingForDebugger"); n != 1 {
		t.Errorf("target being initialized during Close resumed %d times, want 1", n)
	}
}

// Every target is resumed exactly once, as the last call of its pipeline,
// whatever its hooks after the preparing ones do: succeed, fail, panic, or
// outlive the deadline. (A target whose preparation fails is withheld; see
// TestUnpreparedTargetIsWithheld.)
func TestReviewEveryTargetResumedExactlyOnce(t *testing.T) {
	m, fake, rec := start(t, Options{InitTimeout: 300 * time.Millisecond})
	m.AddHook(Hook{Name: "fails", Priority: PriorityNetwork, Types: []string{"*"}, Run: func(_ context.Context, tg *Target) error {
		if tg.ID()[len(tg.ID())-1]%3 == 0 {
			return errors.New("boom")
		}
		return nil
	}})
	m.AddHook(Hook{Name: "panics", Priority: PriorityNetwork, Types: []string{"*"}, Run: func(_ context.Context, tg *Target) error {
		if tg.ID()[len(tg.ID())-1]%3 == 1 {
			panic("hook bug")
		}
		return nil
	}})
	m.AddHook(Hook{Name: "slow", Priority: PriorityTabs, Types: []string{"*"}, Run: func(ctx context.Context, tg *Target) error {
		if tg.ID()[len(tg.ID())-1]%2 == 0 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	types := []string{"page", "iframe", "worker", "service_worker", "shared_worker"}
	const n = 30
	for i := range n {
		sid := target.SessionID(fmt.Sprintf("S%02d", i))
		id := target.ID(fmt.Sprintf("T%02d", i))
		parent := target.SessionID("")
		typ := types[i%len(types)]
		if typ == "iframe" || typ == "worker" {
			parent = target.SessionID(fmt.Sprintf("S%02d", i-i%len(types))) // the page of this group
		}
		attach(t, fake, parent, sid, id, typ, nil)
	}
	for i := range n {
		waitReady(t, m, target.ID(fmt.Sprintf("T%02d", i)))
	}
	for i := range n {
		sid := target.SessionID(fmt.Sprintf("S%02d", i))
		got := methodsOn(fake, sid)
		if c := countOn(got, "Runtime.runIfWaitingForDebugger"); c != 1 || got[len(got)-1] != "Runtime.runIfWaitingForDebugger" {
			t.Errorf("%s: calls %v", sid, got)
		}
	}
	if len(rec.all(EventAttached)) != n {
		t.Errorf("attached events = %d, want %d", len(rec.all(EventAttached)), n)
	}
}
