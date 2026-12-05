package page

import (
	"context"
	"sync"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/input"
)

// cancelAt cancels the caller's context just before the first event of a
// kind, as if the caller gave up between a press and its release.
type cancelAt struct {
	input.NoTiming
	kind   input.StepKind
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (c *cancelAt) Before(ctx context.Context, st input.Step) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st.Kind == c.kind && c.cancel != nil {
		c.cancel()
		c.cancel = nil
		return ctx.Err()
	}
	return nil
}

func (c *cancelAt) arm(cancel context.CancelFunc) {
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
}

func countLog(l []logEntry, typ string) int {
	n := 0
	for _, e := range l {
		if e["type"] == typ {
			n++
		}
	}
	return n
}

func TestCancelledInputReleasesWhatItHeld(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tm := &cancelAt{}
	p := e.open(t, site+"/act/held.html", func(o *Options) { o.Driver = &input.Plain{Timing: tm} })
	txt := snap(t, p, SnapshotOptions{})

	tm.kind = input.StepUp
	ctx, cancel := context.WithCancel(tctx(t))
	tm.arm(cancel)
	if r := p.Click(ctx, ClickOptions{Locator: Locator{Target: refFor(t, txt, `"Press me"`)}, Common: Common{Observe: "none"}}); r.OK {
		t.Fatal("click succeeded although its context was cancelled before the release")
	}
	l := pageLog(t, p, p.s, "")
	if countLog(l, "mousedown") != 1 || countLog(l, "mouseup") != 1 {
		t.Fatalf("want one mousedown and one mouseup, got %v", l)
	}

	tm.kind = input.StepKeyUp
	ctx, cancel = context.WithCancel(tctx(t))
	tm.arm(cancel)
	if r := p.Press(ctx, PressOptions{Keys: "Shift+A", Locator: Locator{Target: refFor(t, txt, `"Note"`)}, Common: Common{Observe: "none"}}); r.OK {
		t.Fatal("press succeeded although its context was cancelled before the release")
	}
	l = pageLog(t, p, p.s, "")
	if d, u := countLog(l, "keydown"), countLog(l, "keyup"); d != 2 || u != 2 {
		t.Fatalf("want Shift and A pressed and released, got %d down / %d up: %v", d, u, l)
	}
}
