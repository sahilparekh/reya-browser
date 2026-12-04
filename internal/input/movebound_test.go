package input

import (
	"errors"
	"testing"
	"time"
)

// A humanized click whose pointer travel goes unanswered (the browser holds a hidden tab's input)
// ends with ErrMoveUnanswered once a move waits longer than MoveTimeout, before any button is
// pressed.
func TestHumanClickMoveTimeout(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 5, "linux")
	hold := make(chan struct{})
	defer close(hold)
	moves := 0
	rg.mu.Lock()
	rg.fail = func(e ev) error {
		if e.Type == "mouseMoved" {
			moves++
			if moves == 3 {
				<-hold
			}
		}
		return nil
	}
	rg.mu.Unlock()
	ctx := WithCallOptions(tctx(t), CallOptions{MoveTimeout: 200 * time.Millisecond})
	start := time.Now()
	err := h.Click(ctx, rg.s, box(600, 400, 100, 30), ClickOpts{})
	if !errors.Is(err, ErrMoveUnanswered) {
		t.Fatalf("err = %v; want ErrMoveUnanswered", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if n := len(ofType(rg.events(), "mousePressed")); n != 0 {
		t.Fatalf("%d presses after the travel failed", n)
	}
}
