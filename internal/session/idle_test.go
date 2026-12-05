package session

import "testing"

// StopIfIdle refuses while a session exists, and once idle refuses every new session.
func TestStopIfIdle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a, _ := caller("a")
	s := h.create(t, a, Config{Name: "one"})
	if h.m.StopIfIdle() {
		t.Fatal("stopped with a session open")
	}
	h.create(t, a, Config{Name: "two"}) // still takes sessions
	for _, n := range []string{s.Name(), "two"} {
		if _, _, err := h.m.Close(ctxT(t), a, n, false); err != nil {
			t.Fatal(err)
		}
	}
	if !h.m.StopIfIdle() {
		t.Fatal("idle manager not stopped")
	}
	_, _, err := h.m.Create(ctxT(t), a, Config{})
	wantCode(t, err, CodeShuttingDown)
	h.m.Shutdown(ctxT(t))
}
