package supervisor

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
)

// fakeDep is a dependency the test loses at will.
type fakeDep struct {
	mu   sync.Mutex
	lost chan struct{}
	err  error
}

func newFakeDep() *fakeDep { return &fakeDep{lost: make(chan struct{})} }

func (d *fakeDep) Lost() <-chan struct{} { return d.lost }

func (d *fakeDep) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func (d *fakeDep) lose(err error) {
	d.mu.Lock()
	d.err = err
	d.mu.Unlock()
	close(d.lost)
}

const codeGone action.Code = "TEST_GONE"

// A lost dependency ends a running browser for good, with its error, even under the on-crash
// restart policy.
func TestLostDependencyEndsTheBrowser(t *testing.T) {
	dep := newFakeDep()
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Requires = dep
	})
	inst := h.instance(t)
	dep.lose(action.New(codeGone, "the display is gone", "Start the session again."))
	d := h.event(t, EventCrashed)
	if d["reason"] != ReasonDependency || d["code"] != string(codeGone) || d["error"] != "the display is gone" {
		t.Errorf("crashed = %v", d)
	}
	h.waitState(t, StateCrashed)
	if _, err := h.s.Instance(context.Background()); codeOf(err) != codeGone {
		t.Errorf("Instance = %v", err)
	}
	if alive(inst.Browser.PID()) {
		t.Error("the browser still runs")
	}
	if h.s.Restarts() != 0 {
		t.Errorf("%d restarts", h.s.Restarts())
	}
}

// A browser that exits because its dependency went away reports the dependency's error, not a
// crash of its own, and is not restarted; one that crashes while the dependency is fine is.
func TestExitWithLostDependencyIsNotRestarted(t *testing.T) {
	dep := newFakeDep()
	h := start(t, fakebrowser.Config{}, func(o *Options) {
		o.Restart = RestartOnCrash
		o.Requires = dep
	})
	h.crash(t, 1)
	h.event(t, EventRestarted)
	h.waitState(t, StateRunning)

	dep.mu.Lock()
	dep.err = errors.New("gone without a code")
	dep.mu.Unlock()
	h.crash(t, 1)
	d := h.event(t, EventCrashed)
	if d["reason"] != ReasonDependency {
		t.Errorf("crashed = %v", d)
	}
	h.waitState(t, StateCrashed)
	if err := h.s.Err(); err == nil || err.Error() != "gone without a code" {
		t.Errorf("Err = %v", err)
	}
	if h.s.Restarts() != 1 {
		t.Errorf("%d restarts", h.s.Restarts())
	}
}
