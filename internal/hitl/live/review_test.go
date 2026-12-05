package live

import (
	"context"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/session"
)

// freeLeakedInputLock unlocks the session's input lock when a defect left it held, so the hub
// can close at the end of the test instead of waiting forever.
func freeLeakedInputLock(r *rig) {
	r.hub.mu.Lock()
	ss := r.hub.sessions["S"]
	r.hub.mu.Unlock()
	if ss == nil {
		return
	}
	// The lock may be held for a moment by input that is being delivered: only a lock that
	// stays held is a leak.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ss.inMu.TryLock() {
			ss.inMu.Unlock()
			return
		}
	}
	ss.inMu.Unlock()
}

// A mouse message from the controller before any frame was drawn returns from handle with the
// session's input lock still held: every later input, release and leave of that session blocks
// for ever (and so does Hub.Close, which waits for the session watcher that leave never stops).
func TestReviewMouseBeforeFirstFrameLeaksInputLock(t *testing.T) {
	r := newRig(t, Options{})
	// No still can be taken and no screencast frame comes: the viewer has nothing drawn yet.
	r.fake.RespondError("Page.getLayoutMetrics", -32000, "not now")
	t.Cleanup(func() { freeLeakedInputLock(r) })

	a := r.dial("s=S")
	a.next(isT("status"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })

	a.send(map[string]any{"t": "mouse", "e": "move", "nx": 0.5, "ny": 0.5})
	a.send(map[string]any{"t": "key", "e": "down", "key": "a", "code": "KeyA", "kc": 65, "text": "a"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := r.fake.WaitFor(ctx, "Input.dispatchKeyEvent"); err != nil {
		t.Fatal("the controller's key never reached the page: the mouse message before the first frame left the input lock held")
	}
}

// The same leaked lock keeps Hub.Close (and so the dashboard's Close, which the API server's
// Shutdown calls) from returning: the viewer's leave waits on the lock, and Close waits for the
// session watcher that only leave stops.
func TestReviewLeakedInputLockHangsHubClose(t *testing.T) {
	r := newRig(t, Options{})
	r.fake.RespondError("Page.getLayoutMetrics", -32000, "not now")
	closed := make(chan struct{})
	t.Cleanup(func() {
		freeLeakedInputLock(r)
		<-closed
	})

	a := r.dial("s=S")
	a.next(isT("status"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.send(map[string]any{"t": "mouse", "e": "move", "nx": 0.5, "ny": 0.5})
	a.send(map[string]any{"t": "hb"})
	time.Sleep(200 * time.Millisecond)

	go func() {
		r.hub.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Hub.Close did not return within 5s after a mouse message that came before the first frame")
	}
}

// Control is tied to "the session is paused", not to the pause it was taken under. When the
// takeover pause ends and another pause (an agent's, a wall's) is already in place by the time
// the watcher looks, the viewer keeps control and its held keys stay down, although the pause
// it took ended and the agent may have driven in between.
func TestReviewControlSurvivesAPauseThatEnded(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("frame"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.send(map[string]any{"t": "key", "e": "down", "key": "Shift", "code": "ShiftLeft", "kc": 16})
	if _, err := r.fake.WaitFor(waitCtx(t), "Input.dispatchKeyEvent"); err != nil {
		t.Fatal(err)
	}

	// The takeover pause p1 was resumed; an agent paused again (p2) before the watcher ran.
	other := session.PauseInfo{ID: "p2", By: session.PauseByAgent, Kind: session.PauseManual, Owner: "agent"}
	r.src.setPaused(&other)
	st := a.next(func(m map[string]any) bool {
		p, _ := m["paused"].(map[string]any)
		return m["t"] == "status" && p != nil && p["id"] == "p2"
	})
	if st["control"] == "you" {
		t.Fatalf("the viewer still holds control under pause p2 it never took (status %v); its Shift key was not released", st)
	}
}
