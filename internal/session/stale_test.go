package session

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// A notice queued for an agent before the service learned a value is not handed to it after,
// whatever it says; one queued after is.
func TestNoticesFromBeforeAChangeAreDropped(t *testing.T) {
	t.Parallel()
	known := epoch.New()
	h := newHarness(t, func(o *Options) { o.Known = known })
	a, _ := caller("mcp:a")
	h.m.notify(a.Owner, Notice{Type: "test.pending", Text: "names 58213376 58213377"})
	h.m.notify(a.Owner, Notice{Type: "test.pending", Text: "names nothing"})
	known.Begin()()
	if ns := h.m.TakeNotices(a.Owner); len(ns) != 0 {
		t.Fatalf("notices from before the change were handed over: %+v", ns)
	}
	h.m.notify(a.Owner, Notice{Type: "test.pending", Text: "after"})
	if ns := h.m.TakeNotices(a.Owner); len(ns) != 1 || ns[0].Text != "after" {
		t.Fatalf("notices after the change: %+v", ns)
	}
	// With no change in between, a notice is handed over as ever.
	h.m.notify(a.Owner, Notice{Type: "test.pending", Text: "kept"})
	if !hasNotice(h.m.TakeNotices(a.Owner), "test.pending", "kept") {
		t.Fatal("a notice was dropped though nothing changed")
	}
}
