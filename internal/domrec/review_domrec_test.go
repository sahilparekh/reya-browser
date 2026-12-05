package domrec_test

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/domrec"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// A page whose full snapshot is larger than the largest batch the recorder may send (MaxBatch, 4
// MiB by default, or the burst) is snapshotted again and again for as long as it is open: every
// drop sets needSnap, a drop does not take tokens, so after every ResnapMS (10 s by default) the
// page pays for another full snapshot (the whole DOM walked, every style sheet inlined, the JSON
// built) that is dropped the same way. Nothing of the page is ever kept (every later batch is
// dropped by the store until a snapshot arrives), while the page sees a long task every ten
// seconds. Shown here with a small MaxBatch and ResnapMS so it runs in seconds.
func TestReviewOversizedSnapshotIsRetakenForever(t *testing.T) {
	chrometest.Require(t)
	site := testsite.Start(t)
	b := chrometest.Launch(t, chrometest.Options(t, site))
	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	st := domrec.DefaultSettings(0)
	st.FlushMS, st.MaxBatch, st.ResnapMS, st.RetryMS = 150, 600, 1000, 200
	type got struct {
		at   time.Time
		lost int
		full int
	}
	var mu sync.Mutex
	var seen []got
	var rec *domrec.Recorder
	rec, err = domrec.New(domrec.Options{Worlds: reg, Settings: st, Deliver: func(bt domrec.Batch) {
		p, ok := rec.Decode(bt)
		if !ok {
			return
		}
		var evs []struct {
			Type int `json:"type"`
		}
		_ = json.Unmarshal(p.Events, &evs)
		g := got{at: bt.At, lost: p.Lost}
		for _, e := range evs {
			if e.Type == 2 {
				g.full++
			}
		}
		mu.Lock()
		seen = append(seen, g)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	m := targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
	m.AddHook(targets.Hook{Name: "domrec", Priority: 40, Types: []string{"page"}, Run: func(ctx context.Context, tg *targets.Target) error {
		return rec.Attach(ctx, tg.Session())
	}})
	t.Cleanup(m.Close)
	if err := m.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	e := &env{b: b, m: m, reg: reg, rec: rec}
	e.open(t, "https://app.test/record/ticker.html")
	t0 := time.Now()
	time.Sleep(9 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	var early, late, full, batches int
	for _, g := range seen {
		batches++
		full += g.full
		switch d := g.at.Sub(t0); {
		case d < 4*time.Second:
			early += g.lost
		case d > 5*time.Second:
			late += g.lost
		}
	}
	t.Logf("%d batches arrived, %d with a full snapshot; events dropped in the page: %d in the first 4 s, %d after 5 s", batches, full, early, late)
	if batches == 0 {
		t.Fatal("nothing arrived, so this proves nothing")
	}
	if full == 0 && late > 0 {
		t.Errorf("the page keeps taking full snapshots that can never be sent (%d events dropped after 5 s, none of %d batches holds a snapshot)", late, batches)
	}
}

// Every Attach starts a goroutine that waits for the tab's session to end, and Detach does not
// stop it: an operator who turns a session's DOM recording off and on leaves one goroutine (with
// its tab and handlers) per tab per toggle until the tab closes.
func TestReviewDetachLeavesAGoroutinePerAttach(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/inner.html")
	e.waitFor(t, "a full snapshot", func(evs []map[string]any) bool { return countType(evs, 2) >= 1 })
	runtime.GC()
	before := runtime.NumGoroutine()
	const toggles = 50
	for i := 0; i < toggles; i++ {
		e.rec.Detach(ctx(t), s)
		if err := e.rec.Attach(ctx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	runtime.GC()
	after := runtime.NumGoroutine()
	t.Logf("goroutines: %d before, %d after %d off/on toggles of one tab", before, after, toggles)
	if after-before >= toggles {
		t.Errorf("%d goroutines more after %d toggles of one recorded tab", after-before, toggles)
	}
}
