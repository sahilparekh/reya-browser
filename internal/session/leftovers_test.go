package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// incompleteClose makes every session close of h report BROWSER_CLOSE_INCOMPLETE, as a close does
// on Windows when a process is still finishing its termination after the wait. The browser is
// really closed: the supervisor's later look (CloseAgain) finds it gone.
func incompleteClose(h *harness) {
	h.m.closeSup = func(sup *supervisor.Supervisor, ctx context.Context, force bool) (launcher.CloseReport, error) {
		rep, _ := sup.Close(ctx, force)
		rep.ConfirmedGone = false
		return rep, action.New(launcher.CodeCloseIncomplete, "the browser could not be confirmed gone", "")
	}
}

// lookAgainNow runs one round of looks at every leftover, as the reaper's tick does once they are
// due.
func (h *harness) lookAgainNow(t *testing.T) {
	t.Helper()
	h.m.leftoverRun.Lock()
	defer h.m.leftoverRun.Unlock()
	h.m.retryLeftovers(ctxT(t), true)
}

func (h *harness) leftoverOf(id string) *leftover {
	h.m.lmu.Lock()
	defer h.m.lmu.Unlock()
	return h.m.leftovers[id]
}

// A throwaway profile kept after an incomplete close is removed by a later look, once the browser
// is confirmed gone; the session's other cleanup is not held up by it.
func TestLeftoverThrowawayProfileRemovedOnceGone(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	incompleteClose(h)
	a, _ := caller("mcp:a:1:1")
	s := h.create(t, a, Config{Name: "gh"})
	dir := filepath.Join(h.o.EphemeralRoot, s.ID())
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	if !present(dir) {
		t.Fatal("the throwaway profile was removed although the browser was not confirmed gone")
	}
	if h.leftoverOf(s.ID()) == nil {
		t.Fatal("the kept throwaway profile is not looked at again")
	}
	if !profile.LockHeld(filepath.Join(dir, profile.LockFile)) {
		t.Error("the kept throwaway profile is not locked while it waits for another look")
	}
	h.lookAgainNow(t)
	if present(dir) {
		t.Error("the throwaway profile is still there after the browser was confirmed gone")
	}
	if h.leftoverOf(s.ID()) != nil {
		t.Error("the removed throwaway profile is still on the list")
	}
}

// A kept throwaway profile that a running process still uses as its user-data-dir is never
// removed, whatever the browser's re-check says; once the process is gone it is.
func TestLeftoverInUseIsKept(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	incompleteClose(h)
	a, _ := caller("mcp:a:1:1")
	s := h.create(t, a, Config{Name: "gh"})
	dir := filepath.Join(h.o.EphemeralRoot, s.ID())
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	pid := fakebrowser.StartDetached(t, time.Minute, "--user-data-dir="+filepath.Join(dir, profile.UserDataDir))
	h.lookAgainNow(t)
	if !present(dir) || h.leftoverOf(s.ID()) == nil {
		t.Fatal("a throwaway profile a running process uses was removed")
	}
	if err := killPID(pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for present(dir) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		h.lookAgainNow(t)
	}
	if present(dir) {
		t.Error("the throwaway profile is still there after the process that used it ended")
	}
}

// A browser that stays unconfirmed is looked at a bounded number of times; then its throwaway
// profile is let go of (unlocked, for the next start-up sweep), never removed.
func TestLeftoverLooksAreBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	incompleteClose(h)
	a, _ := caller("mcp:a:1:1")
	s := h.create(t, a, Config{Name: "gh"})
	dir := filepath.Join(h.o.EphemeralRoot, s.ID())
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	l := h.leftoverOf(s.ID())
	if l == nil {
		t.Fatal("not kept for another look")
	}
	looks := 0
	h.m.lmu.Lock()
	l.recheck = func(context.Context) (launcher.CloseReport, error) {
		looks++
		return launcher.CloseReport{}, action.New(launcher.CodeCloseIncomplete, "still not confirmed gone", "")
	}
	h.m.lmu.Unlock()
	for range leftoverTries + 3 {
		h.lookAgainNow(t)
	}
	if looks != leftoverTries {
		t.Errorf("%d looks, want %d", looks, leftoverTries)
	}
	if h.leftoverOf(s.ID()) != nil {
		t.Error("still on the list after the last look")
	}
	if !present(dir) {
		t.Error("removed although the browser was never confirmed gone")
	}
	if profile.LockHeld(filepath.Join(dir, profile.LockFile)) {
		t.Error("still locked after it was let go of")
	}
}

// A persistent profile is never put on the list, and never removed, after an incomplete close.
func TestLeftoverNeverAPersistentProfile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	incompleteClose(h)
	a, _ := caller("mcp:a:1:1")
	s := h.create(t, a, Config{Name: "gh", Profile: "work", CreateProfile: true})
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	if h.leftoverOf(s.ID()) != nil {
		t.Fatal("a persistent profile's session was put on the list")
	}
	h.lookAgainNow(t)
	if !present(filepath.Join(h.store.Root(), "work")) {
		t.Error("the persistent profile is gone")
	}
	entries, err := os.ReadDir(h.o.EphemeralRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("throwaway directories left: %v", entries)
	}
}

// Shutdown looks at the kept throwaway profiles once more and removes those whose browser is
// confirmed gone.
func TestLeftoverLookedAtOnShutdown(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	incompleteClose(h)
	a, _ := caller("mcp:a:1:1")
	s := h.create(t, a, Config{Name: "gh"})
	dir := filepath.Join(h.o.EphemeralRoot, s.ID())
	if _, _, err := h.m.Close(ctxT(t), a, "gh", false); err != nil {
		t.Fatal(err)
	}
	if !present(dir) {
		t.Fatal("removed at once")
	}
	h.m.Shutdown(ctxT(t))
	if present(dir) {
		t.Error("the throwaway profile is still there after Shutdown")
	}
	if h.leftoverOf(s.ID()) != nil {
		t.Error("still on the list after Shutdown")
	}
}
