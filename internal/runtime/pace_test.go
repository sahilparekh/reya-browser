package runtime

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// A call's override adds slower levels on top of the session's; it never removes the session's.
func TestPacingLevelsOnlySlowDown(t *testing.T) {
	for _, c := range []struct {
		base, override pace.Level
		want           []pace.Level
	}{
		{pace.LevelStandard, "", []pace.Level{pace.LevelStandard}},
		{pace.LevelStandard, pace.LevelStrict, []pace.Level{pace.LevelStandard, pace.LevelStrict}},
		{pace.LevelStrict, pace.LevelStandard, []pace.Level{pace.LevelStrict}},
		{pace.LevelStrict, pace.LevelOff, []pace.Level{pace.LevelStrict}},
		{pace.LevelOff, pace.LevelStandard, []pace.Level{pace.LevelOff, pace.LevelStandard}},
		{pace.LevelOff, pace.LevelStrict, []pace.Level{pace.LevelOff, pace.LevelStandard, pace.LevelStrict}},
	} {
		if got := newPacing(c.base, nil).levels(c.override); !slices.Equal(got, c.want) {
			t.Errorf("base %s override %q: %v, want %v", c.base, c.override, got, c.want)
		}
	}
	for mode, want := range map[string]pace.Level{"off": pace.LevelOff, "strict": pace.LevelStrict, "standard": pace.LevelStandard, "": pace.LevelStandard} {
		if got := paceLevel(mode); got != want {
			t.Errorf("paceLevel(%q) = %s", mode, got)
		}
	}
}

// A main-frame 429 backs the site off even with pacing off, and is remembered per tab.
func TestPacingObservesDocuments(t *testing.T) {
	pc := newPacing(pace.LevelOff, func(l pace.Level) pace.Config {
		c := pace.Defaults(l)
		c.MaxWait = 50 * time.Millisecond
		return c
	})
	ctx := context.Background()
	if w, err := pc.wait(ctx, "https://shop.example.com/", pace.Navigation, ""); err != nil || w.Slowed() {
		t.Fatalf("off: %+v %v", w, err)
	}
	h := http.Header{}
	h.Set("Retry-After", "60")
	pc.observe(network.DocumentResponse{Tab: "t1", URL: "https://www.example.com/x", Status: 429, Header: h})
	if d, ok := pc.doc("t1"); !ok || d.Seq != 1 || d.Status != 429 || pc.docSeq() != 1 {
		t.Fatalf("doc: %+v %v", d, ok)
	}
	// The same registrable domain is held back: the wait would exceed the cap, so it fails.
	if _, err := pc.wait(ctx, "https://shop.example.com/", pace.Navigation, ""); err == nil {
		t.Fatal("a 429 did not hold the site back")
	}
	if _, err := pc.wait(ctx, "https://other.test/", pace.Navigation, ""); err != nil {
		t.Fatalf("another site was held back: %v", err)
	}
}

// A tab's last document answer is dropped when the tab tracker reports the tab closed, and the
// event still reaches the bus.
func TestPacingForgetsClosedTabs(t *testing.T) {
	pc := newPacing(pace.LevelStandard, nil)
	pc.observe(network.DocumentResponse{Tab: "t1", URL: "https://a.test/", Status: 200, Header: http.Header{}})
	pc.observe(network.DocumentResponse{Tab: "t2", URL: "https://b.test/", Status: 200, Header: http.Header{}})
	bus := events.New(events.Config{})
	defer bus.Close()
	bus.OpenSession("s")
	tb := tabBus{Bus: bus, closed: pc.forget}
	tb.Publish(events.Event{Session: "s", Tab: "t1", Type: tabs.EventTabClosed})
	tb.Publish(events.Event{Session: "s", Tab: "t2", Type: "tab.opened"})
	if _, ok := pc.doc("t1"); ok {
		t.Error("the closed tab's document is still kept")
	}
	if _, ok := pc.doc("t2"); !ok {
		t.Error("an open tab's document was dropped")
	}
	if evs, _, _ := bus.ReadSince(events.Filter{Session: "s"}, 0, 10); len(evs) != 2 {
		t.Errorf("%d events on the bus, want 2", len(evs))
	}
	(tabBus{closed: pc.forget}).Publish(events.Event{Tab: "t2", Type: tabs.EventTabClosed})
	if _, ok := pc.doc("t2"); ok {
		t.Error("without a bus the closed tab is still kept")
	}
}
