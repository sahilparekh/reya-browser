package session

import (
	"testing"
)

// No agent ends a pause it did not start: not another agent that holds the lease afterwards, not
// through cancel, not by pausing again first, and not by closing the session under a pause of
// the service or the operator.
func TestReviewAgentsEndOnlyTheirOwnPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := Caller{Owner: "cli:a"}
	b := Caller{Owner: "cli:b"}
	op := Caller{Owner: "api:operator", Human: true}
	h.create(t, a, Config{Name: "w"})
	info, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{Reason: "solve it"})
	if err != nil {
		t.Fatal(err)
	}
	// A leaves; B takes the session over and finds it paused.
	if _, _, err := h.m.Release(ctxT(t), a, "w", false); err != nil {
		t.Fatal(err)
	}
	if err := h.read(t, b, "w"); err != nil {
		t.Fatalf("B's read: %v", err)
	}
	if again, created, err := h.m.Pause(ctxT(t), b, "w", PauseRequest{}); err != nil || created || again.ID != info.ID || again.Owner != a.Owner {
		t.Fatalf("B's pause = %+v %v %v", again, created, err)
	}
	if _, err := h.m.Resume(ctxT(t), b, "w"); err == nil {
		t.Fatal("another agent resumed the pause after taking the lease")
	}
	if _, err := h.m.Cancel(ctxT(t), b, "w"); err == nil {
		t.Fatal("another agent cancelled the pause")
	}
	if _, err := h.drive(t, b, "w"); err == nil {
		t.Fatal("another agent drove the paused session")
	}
	// The service's pause: neither agent ends it, by resume, cancel or close.
	if _, err := h.m.Resume(ctxT(t), op, "w"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.Pause(ctxT(t), Caller{Owner: "service"}, "w", PauseRequest{By: PauseByAuto, Kind: PauseWall}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Caller{a, b} {
		if _, err := h.m.Resume(ctxT(t), c, "w"); err == nil {
			t.Errorf("%s resumed the service's pause", c.Owner)
		}
		if _, err := h.m.Cancel(ctxT(t), c, "w"); err == nil {
			t.Errorf("%s cancelled the service's pause", c.Owner)
		}
		if _, _, err := h.m.Close(ctxT(t), c, "w", true); err == nil {
			t.Errorf("%s closed the session under the service's pause", c.Owner)
		}
		if _, ok := h.m.PauseOf("w"); !ok {
			t.Fatalf("the service's pause ended after %s's calls", c.Owner)
		}
	}
	// An agent cannot pose as the operator.
	if _, _, err := h.m.Pause(ctxT(t), a, "w", PauseRequest{By: PauseByOperator}); err == nil {
		t.Error("an agent paused as the operator")
	}
}
