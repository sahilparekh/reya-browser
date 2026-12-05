package detect

import (
	"testing"
	"time"
)

// A browser that sat untouched after its start before anything attached to it, as a warm pool's
// browser waits for its session, passes the whole suite as a newly started one does: the same
// checks pass, and the same known failures are the only failures.
func TestHeadlessAfterIdle(t *testing.T) {
	h, ctx := startHarnessWith(t, true, func(o *Options) { o.IdleBeforeAttach = 8 * time.Second })
	rep, err := h.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertReport(t, rep, "headless")
	a := rep.Audit
	if len(a.BannedSent) > 0 || len(a.Denied) > 0 || a.MainWorld > 0 || a.Truncated {
		t.Errorf("run audit %+v", a)
	}
	t.Logf("after 8s idle: pass %d, fail %d, known %d, n/a %d; %d calls",
		rep.Summary.Pass, rep.Summary.Fail, rep.Summary.Known, rep.Summary.NA, a.Calls)
}
