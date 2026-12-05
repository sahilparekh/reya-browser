package runtime

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/page"
)

func TestActivation(t *testing.T) {
	for _, c := range []struct {
		headless, raise bool
		want            page.Activation
	}{
		{true, false, page.ActivateRaise},
		{true, true, page.ActivateRaise},
		{false, false, page.ActivateInWindow},
		{false, true, page.ActivateRaise},
	} {
		if got := activation(c.headless, c.raise); got != c.want {
			t.Errorf("headless=%v raise=%v: %s", c.headless, c.raise, got)
		}
	}
}

func TestInterruptedMarksEngineNotices(t *testing.T) {
	mk := func(types ...string) *action.Result {
		r := &action.Result{OK: true}
		for _, typ := range types {
			r.AddNotice(typ, "x", nil)
		}
		return r
	}
	if r := interrupted(mk("dialog.opened", "input.stopped")); r.Data[Interrupted] != "dialog" {
		t.Errorf("dialog: %v", r.Data)
	}
	if r := interrupted(mk("tab.closed")); r.Data[Interrupted] != "closed" {
		t.Errorf("closed: %v", r.Data)
	}
	if r := interrupted(mk("dialog.opened")); r.Data != nil {
		t.Errorf("a dialog that was open already is not an interruption: %v", r.Data)
	}
	failed := &action.Result{Error: action.New("ELEMENT_NOT_FOUND", "x", "y")}
	failed.AddNotice("tab.closed", "x", nil)
	if r := interrupted(failed); r.Data != nil {
		t.Errorf("a failed action is not marked: %v", r.Data)
	}
	if interrupted(nil) != nil {
		t.Error("nil")
	}
}

func TestMetaBytesScaleWithEntries(t *testing.T) {
	if got := metaBytesFor(5000); got != 32<<20 {
		t.Errorf("5000: %d", got)
	}
	if got := metaBytesFor(100); got != 32<<20 {
		t.Errorf("100: %d", got)
	}
	if got := metaBytesFor(50_000); got < 300<<20 || got > 330<<20 {
		t.Errorf("50000: %d", got)
	}
}
