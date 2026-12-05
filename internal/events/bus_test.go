package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func seqs(evs []Event) []uint64 {
	out := make([]uint64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

func seqRange(from, to uint64) []uint64 {
	var out []uint64
	for s := from; s <= to; s++ {
		out = append(out, s)
	}
	return out
}

// TestPublishThroughputAndLatency is 01-BUS-01: publishing sustains at least 300 000 events/s on one
// goroutine, and p99 publish latency stays under 20 µs while subscribers are stalled. The numeric
// thresholds are only enforced without -race and -short, since the race detector slows everything down.
func TestPublishThroughputAndLatency(t *testing.T) {
	b := New(Config{})
	defer b.Close()
	tiny := b.Subscribe(Filter{Session: AllSessions}, 1)            // stalls after one event
	full := b.Subscribe(Filter{Session: AllSessions}, 0)            // stalls after the default buffer fills
	other := b.Subscribe(Filter{Session: "s_other", Types: nil}, 1) // never matches, stays subscribed
	defer other.Close()

	sessions := []string{"s_a", "s_b", "s_c"}
	data := json.RawMessage(`{"url":"https://app.test/api/items?page=2","status":200,"mime":"application/json"}`)
	n := 300_000
	if raceEnabled || testing.Short() {
		n = 30_000
	}
	lat := make([]time.Duration, n)
	start := time.Now()
	for i := range n {
		t0 := time.Now()
		b.Publish(Event{Session: sessions[i%3], Tab: "t1", Type: "network.response", Data: data})
		lat[i] = time.Since(t0)
	}
	elapsed := time.Since(start)
	slices.Sort(lat)
	p99 := lat[n*99/100]
	rate := float64(n) / elapsed.Seconds()
	t.Logf("published %d events in %v: %.0f events/s, p50 %v, p99 %v, max %v", n, elapsed, rate, lat[n/2], p99, lat[n-1])

	for _, s := range []Subscription{tiny, full} {
		var le *LaggedError
		if err := s.Err(); !errors.As(err, &le) || action.CodeOf(err) != CodeLagged {
			t.Fatalf("stalled subscriber: Err = %v, want a lagged error", err)
		}
	}
	if other.Err() != nil {
		t.Fatalf("non-matching subscriber was dropped: %v", other.Err())
	}
	if b.Head() != uint64(n) {
		t.Fatalf("Head = %d, want %d", b.Head(), n)
	}

	if raceEnabled || testing.Short() {
		t.Skip("thresholds not enforced under -race or -short")
	}
	if rate < 300_000 {
		t.Errorf("throughput %.0f events/s, want >= 300000", rate)
	}
	if p99 >= 20*time.Microsecond {
		t.Errorf("p99 publish latency %v, want < 20µs", p99)
	}
}

// BenchmarkPublish is the benchmark half of 01-BUS-01.
func BenchmarkPublish(b *testing.B) {
	bus := New(Config{})
	defer bus.Close()
	stalled := bus.Subscribe(Filter{Session: AllSessions}, 1)
	defer stalled.Close()
	data := json.RawMessage(`{"url":"https://app.test/","status":200}`)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		bus.Publish(Event{Session: "s_a", Tab: "t1", Type: "network.response", Data: data})
	}
}

// BenchmarkPublishParallel measures publishing from many goroutines into several sessions (01-BUS-01).
func BenchmarkPublishParallel(b *testing.B) {
	bus := New(Config{})
	defer bus.Close()
	data := json.RawMessage(`{"url":"https://app.test/","status":200}`)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			bus.Publish(Event{Session: fmt.Sprintf("s_%d", i%3), Type: "network.response", Data: data})
			i++
		}
	})
}

// TestReadSinceRandomCursors is 01-BUS-02: with three sessions interleaved, paging with ReadSince from random
// cursors, under several filters and random limits, returns exactly the expected events: no loss, no
// duplicates, no gap while everything is retained.
func TestReadSinceRandomCursors(t *testing.T) {
	b := New(Config{})
	rng := rand.New(rand.NewPCG(1, 2))
	sessions := []string{"s_a", "s_b", "s_c", ""}
	types := []string{"tab.opened", "tab.closed", "network.request", "network.response", "dialog.opened"}
	var log []Event
	for i := range 3000 {
		e := Event{
			Session: sessions[rng.IntN(len(sessions))],
			Tab:     fmt.Sprintf("t%d", rng.IntN(3)+1),
			Type:    types[rng.IntN(len(types))],
			Data:    json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)),
		}
		e.Seq = b.Publish(e)
		if e.Seq != uint64(i+1) {
			t.Fatalf("seq = %d, want %d", e.Seq, i+1)
		}
		log = append(log, e)
	}

	filters := []Filter{
		{Session: AllSessions},
		{Session: "s_a"},
		{Session: "s_b", Types: []string{"tab.*"}},
		{Session: DaemonSession},
		{Session: AllSessions, Tab: "t2", Types: []string{"network.*", "dialog.opened"}},
		{Session: "s_c", Tab: "t3"},
		{Session: "s_missing"},
	}
	for _, f := range filters {
		for range 40 {
			cursor := uint64(rng.IntN(len(log) + 1))
			var want []uint64
			for _, e := range log {
				if e.Seq > cursor && f.Match(e) {
					want = append(want, e.Seq)
				}
			}
			var got []uint64
			since := cursor
			for pages := 0; ; pages++ {
				if pages > len(log) {
					t.Fatalf("filter %+v: paging did not terminate", f)
				}
				p := b.Read(f, since, rng.IntN(50)+1)
				if p.Gap != nil {
					t.Fatalf("filter %+v cursor %d: unexpected gap %+v", f, since, *p.Gap)
				}
				for _, e := range p.Events {
					if !f.Match(e) || !bytes.Equal(e.Data, log[e.Seq-1].Data) {
						t.Fatalf("filter %+v: wrong event %+v", f, e)
					}
				}
				got = append(got, seqs(p.Events)...)
				if p.Next < since {
					t.Fatalf("cursor went backwards: %d -> %d", since, p.Next)
				}
				since = p.Next
				if !p.More {
					break
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("filter %+v cursor %d: got %d events, want %d\n got %v\nwant %v", f, cursor, len(got), len(want), got, want)
			}
			if since != uint64(len(log)) {
				t.Fatalf("final cursor = %d, want head %d", since, len(log))
			}
		}
	}
}

// TestConcurrentPublishAndRead is 01-BUS-02 under concurrency: three sessions publish at once while readers
// follow with Wait. Every reader sees every event of its view exactly once and in seq order.
func TestConcurrentPublishAndRead(t *testing.T) {
	b := New(Config{})
	const perSession = 5000
	sessions := []string{"s_a", "s_b", "s_c"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	follow := func(f Filter, want int) ([]Event, error) {
		var got []Event
		var since uint64
		for len(got) < want {
			p, err := b.Wait(ctx, f, since, 0)
			if err != nil {
				return got, err
			}
			if p.Gap != nil {
				return got, fmt.Errorf("unexpected gap %+v", *p.Gap)
			}
			got = append(got, p.Events...)
			since = p.Next
		}
		return got, nil
	}

	type result struct {
		f   Filter
		got []Event
		err error
	}
	readers := []Filter{{Session: AllSessions}, {Session: "s_b"}, {Session: AllSessions, Types: []string{"tab.*"}}}
	wants := []int{3 * perSession, perSession, 3 * perSession / 2}
	results := make(chan result, len(readers))
	var wg sync.WaitGroup
	for i, f := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := follow(f, wants[i])
			results <- result{f, got, err}
		}()
	}
	for _, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perSession {
				typ := "tab.opened"
				if i%2 == 1 {
					typ = "network.request"
				}
				b.Publish(Event{Session: s, Type: typ, Data: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))})
			}
		}()
	}
	wg.Wait()
	close(results)

	for r := range results {
		if r.err != nil {
			t.Fatalf("reader %+v: %v", r.f, r.err)
		}
		var prev uint64
		for _, e := range r.got {
			if e.Seq <= prev {
				t.Fatalf("reader %+v: seq %d after %d (duplicate or out of order)", r.f, e.Seq, prev)
			}
			prev = e.Seq
			if !r.f.Match(e) {
				t.Fatalf("reader %+v got non-matching %+v", r.f, e)
			}
		}
		if r.f.Session == AllSessions && len(r.f.Types) == 0 {
			if !slices.Equal(seqs(r.got), seqRange(1, 3*perSession)) {
				t.Fatalf("all-sessions reader missed events")
			}
		}
	}
}

// TestGapAfterOverflow is 01-BUS-03: once a ring overflows, a cursor older than its retention gets
// gap{oldest, dropped} along with everything still retained, and a cursor within retention gets no gap.
func TestGapAfterOverflow(t *testing.T) {
	b := New(Config{MaxEvents: 10})
	for range 25 {
		b.Publish(Event{Session: "s_a", Type: "tab.opened"})
	}
	cases := []struct {
		since uint64
		gap   *Gap
	}{
		{0, &Gap{Oldest: 16, Dropped: 15}},
		{5, &Gap{Oldest: 16, Dropped: 10}},
		{14, &Gap{Oldest: 16, Dropped: 1}},
		{15, nil},
		{20, nil},
	}
	for _, c := range cases {
		p := b.Read(Filter{Session: "s_a"}, c.since, 0)
		if (p.Gap == nil) != (c.gap == nil) || (p.Gap != nil && *p.Gap != *c.gap) {
			t.Errorf("since %d: gap = %+v, want %+v", c.since, p.Gap, c.gap)
		}
		from := max(c.since+1, 16)
		if !slices.Equal(seqs(p.Events), seqRange(from, 25)) {
			t.Errorf("since %d: events %v, want %d..25", c.since, seqs(p.Events), from)
		}
		if p.Next != 25 || p.More {
			t.Errorf("since %d: next %d more %v, want 25 false", c.since, p.Next, p.More)
		}
	}

	// The same through ReadSince, the Bus interface form.
	evs, next, gap := b.ReadSince(Filter{Session: "s_a"}, 3, 2)
	if gap == nil || *gap != (Gap{Oldest: 16, Dropped: 12}) || !slices.Equal(seqs(evs), []uint64{16, 17}) || next != 17 {
		t.Errorf("ReadSince = %v, %d, %+v", seqs(evs), next, gap)
	}
}

// TestGapIsolatedPerSession is 01-BUS-03: a chatty session overflowing its ring does not evict a quiet
// session's events; the all-sessions view reports a gap only for what was actually lost.
func TestGapIsolatedPerSession(t *testing.T) {
	b := New(Config{MaxEvents: 5})
	quiet := b.Publish(Event{Session: "s_quiet", Type: "tab.opened"}) // seq 1
	for range 20 {
		b.Publish(Event{Session: "s_chatty", Type: "network.request"}) // seqs 2..21
	}
	p := b.Read(Filter{Session: "s_quiet"}, 0, 0)
	if p.Gap != nil || !slices.Equal(seqs(p.Events), []uint64{quiet}) {
		t.Fatalf("quiet session: %v gap %+v", seqs(p.Events), p.Gap)
	}
	p = b.Read(Filter{Session: AllSessions}, 0, 0)
	if p.Gap == nil || *p.Gap != (Gap{Oldest: 1, Dropped: 15}) {
		t.Fatalf("all sessions gap = %+v", p.Gap)
	}
	if want := append([]uint64{1}, seqRange(17, 21)...); !slices.Equal(seqs(p.Events), want) {
		t.Fatalf("all sessions events = %v, want %v", seqs(p.Events), want)
	}
	// A cursor past the chatty ring's evictions: no gap.
	if p := b.Read(Filter{Session: AllSessions}, 16, 0); p.Gap != nil {
		t.Fatalf("since 16: unexpected gap %+v", *p.Gap)
	}
}

// TestGapByteCap is 01-BUS-03 for the byte cap: big events evict old ones before the count cap is reached,
// and a single event larger than the cap is still kept as the newest.
func TestGapByteCap(t *testing.T) {
	big := json.RawMessage(`"` + string(bytes.Repeat([]byte("x"), 1000)) + `"`)
	b := New(Config{MaxBytes: 3500})
	for range 10 {
		b.Publish(Event{Session: "s", Type: "network.response", Data: big})
	}
	p := b.Read(Filter{Session: "s"}, 0, 0)
	if len(p.Events) != 3 || p.Gap == nil || *p.Gap != (Gap{Oldest: 8, Dropped: 7}) {
		t.Fatalf("got %v gap %+v, want 8..10 with gap{8,7}", seqs(p.Events), p.Gap)
	}
	huge := json.RawMessage(`"` + string(bytes.Repeat([]byte("y"), 10000)) + `"`)
	seq := b.Publish(Event{Session: "s", Type: "network.response", Data: huge})
	p = b.Read(Filter{Session: "s"}, 0, 0)
	if !slices.Equal(seqs(p.Events), []uint64{seq}) {
		t.Fatalf("oversized event: got %v, want only %d", seqs(p.Events), seq)
	}
}

// TestSubscriberLagResume is 01-BUS-03 for live consumers: a full subscriber is dropped with a lagged error
// whose Next lets ReadSince pick up exactly where the channel stopped.
func TestSubscriberLagResume(t *testing.T) {
	b := New(Config{})
	sub := b.Subscribe(Filter{Session: "s_a"}, 2)
	b.Publish(Event{Session: "s_a", Type: "a"}) // 1, delivered
	b.Publish(Event{Session: "s_b", Type: "a"}) // 2, filtered out
	b.Publish(Event{Session: "s_a", Type: "a"}) // 3, delivered
	b.Publish(Event{Session: "s_b", Type: "a"}) // 4, filtered out
	b.Publish(Event{Session: "s_a", Type: "a"}) // 5, channel full: dropped here
	b.Publish(Event{Session: "s_a", Type: "a"}) // 6

	var got []uint64
	for e := range sub.C() {
		got = append(got, e.Seq)
	}
	var le *LaggedError
	if err := sub.Err(); !errors.As(err, &le) || action.CodeOf(err) != CodeLagged {
		t.Fatalf("Err = %v, want lagged", err)
	}
	if le.Next != 4 {
		t.Fatalf("LaggedError.Next = %d, want 4", le.Next)
	}
	evs, _, gap := b.ReadSince(Filter{Session: "s_a"}, le.Next, 0)
	got = append(got, seqs(evs)...)
	if gap != nil || !slices.Equal(got, []uint64{1, 3, 5, 6}) {
		t.Fatalf("delivered+resumed = %v (gap %+v), want [1 3 5 6]", got, gap)
	}
	sub.Close() // closing an ended subscription is a no-op
}

// TestGapAfterSessionReaped is 01-BUS-03 for closed sessions: their ring stays readable for the retention
// window, then is released, and old cursors get a gap instead of silently missing events.
func TestGapAfterSessionReaped(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	b := New(Config{Now: clock})
	for range 3 {
		b.Publish(Event{Session: "s_gone", Type: "tab.opened"}) // 1..3
	}
	b.Publish(Event{Session: "s_live", Type: "tab.opened"}) // 4
	b.CloseSession("s_gone")
	advance(DefaultClosedRetention - time.Second)
	if p := b.Read(Filter{Session: "s_gone"}, 0, 0); len(p.Events) != 3 || p.Gap != nil {
		t.Fatalf("within retention: %v gap %+v", seqs(p.Events), p.Gap)
	}
	advance(2 * time.Second)
	p := b.Read(Filter{Session: "s_gone"}, 0, 0)
	if len(p.Events) != 0 || p.Gap == nil || *p.Gap != (Gap{Oldest: 5, Dropped: 3}) {
		t.Fatalf("after reap: %v gap %+v", seqs(p.Events), p.Gap)
	}
	p = b.Read(Filter{Session: AllSessions}, 1, 0)
	if !slices.Equal(seqs(p.Events), []uint64{4}) || p.Gap == nil || p.Gap.Dropped != 2 {
		t.Fatalf("all sessions after reap: %v gap %+v", seqs(p.Events), p.Gap)
	}
	if p := b.Read(Filter{Session: AllSessions}, 3, 0); p.Gap != nil {
		t.Fatalf("cursor past the reaped events: unexpected gap %+v", *p.Gap)
	}

	// Reopening cancels a pending close.
	b.Publish(Event{Session: "s_back", Type: "tab.opened"})
	b.CloseSession("s_back")
	b.OpenSession("s_back")
	advance(2 * DefaultClosedRetention)
	if p := b.Read(Filter{Session: "s_back"}, 0, 0); len(p.Events) != 1 {
		t.Fatalf("reopened session lost its events: %v", seqs(p.Events))
	}
}

// TestCursorFromFuture is 01-BUS-03: a cursor ahead of the bus (from before a daemon restart) restarts the
// read from the beginning and is flagged with a gap.
func TestCursorFromFuture(t *testing.T) {
	b := New(Config{})
	b.Publish(Event{Session: "s", Type: "a"})
	b.Publish(Event{Session: "s", Type: "a"})
	p := b.Read(Filter{Session: "s"}, 1840, 0)
	if p.Gap == nil || p.Gap.Oldest != 1 || !slices.Equal(seqs(p.Events), []uint64{1, 2}) || p.Next != 2 {
		t.Fatalf("got %v next %d gap %+v", seqs(p.Events), p.Next, p.Gap)
	}
}

// TestLossIndexLongRing is 01-BUS-03 for long-lived rings: the eviction index stays bounded; cs(x) bounds
// always contain the exact value and are exact for cursors the ring handed out; and loss counts never
// undercount.
func TestLossIndexLongRing(t *testing.T) {
	r := newRing("s", 1, DefaultMaxBytes)
	var stored []uint64
	for s := uint64(2); s < 2+20_000*3; s += 3 { // non-contiguous seqs, as with a shared sequence
		r.push(Event{Seq: s})
		stored = append(stored, s)
	}
	if len(r.marks) > maxMarks {
		t.Fatalf("marks grew to %d", len(r.marks))
	}
	cs := func(x uint64) uint64 {
		return uint64(sort.Search(len(stored), func(i int) bool { return stored[i] > x }))
	}
	exactLost := func(a, b uint64) uint64 { return min(cs(b), r.evicted) - min(cs(a), r.evicted) }
	if got := r.dropped(0, r.lastStored); got != r.evicted {
		t.Fatalf("dropped(0, last) = %d, want %d", got, r.evicted)
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for range 1000 {
		x := uint64(rng.IntN(int(r.lastStored) + 10))
		lo, hi := r.csBounds(x)
		if c := cs(x); lo > c || hi < c || hi-lo >= r.stride {
			t.Fatalf("csBounds(%d) = [%d,%d], exact %d, stride %d", x, lo, hi, c, r.stride)
		}
		y := x + uint64(rng.IntN(5000))
		if got, want := r.dropped(x, y), exactLost(x, y); got < want {
			t.Fatalf("dropped(%d,%d) = %d < exact %d", x, y, got, want)
		}
	}
	// Cursors within the last maxMarks evictions are exact.
	for range 1000 {
		x := stored[int(r.evicted)-maxMarks+rng.IntN(maxMarks)] + uint64(rng.IntN(3))
		if lo, hi := r.csBounds(x); lo != hi || lo != cs(x) {
			t.Fatalf("recent csBounds(%d) = [%d,%d], exact %d", x, lo, hi, cs(x))
		}
	}
	// A cursor the ring handed out stays exact after everything around it is evicted.
	x := stored[100] + 1
	r2 := newRing("s", 1, DefaultMaxBytes)
	for _, s := range stored[:101] {
		r2.push(Event{Seq: s})
	}
	r2.noteCursor(x)
	for _, s := range stored[101:] {
		r2.push(Event{Seq: s})
	}
	if lo, hi := r2.csBounds(x); lo != 101 || hi != 101 {
		t.Fatalf("noted cursor bounds = [%d,%d], want 101", lo, hi)
	}
}

// TestScanCap checks that a selective read over full rings examines at most MaxScan events per call while
// holding the lock, returns More with a valid Next, and repeated calls (and Wait) make progress to the end.
func TestScanCap(t *testing.T) {
	b := New(Config{MaxScan: 100})
	for i := range 1000 {
		b.Publish(Event{Session: fmt.Sprintf("s%d", i%4), Type: "network.request"})
	}
	b.Publish(Event{Session: "s2", Type: "dialog.opened"}) // 1001, the only match
	f := Filter{Session: AllSessions, Types: []string{"dialog.*"}}
	p := b.Read(f, 0, 0)
	if len(p.Events) != 0 || !p.More || p.Next != 100 {
		t.Fatalf("first read: %v more %v next %d", seqs(p.Events), p.More, p.Next)
	}
	var got []uint64
	since, calls := uint64(0), 0
	for {
		calls++
		p := b.Read(f, since, 0)
		if p.Next <= since && p.More {
			t.Fatalf("no progress at %d", since)
		}
		got = append(got, seqs(p.Events)...)
		since = p.Next
		if !p.More {
			break
		}
	}
	if !slices.Equal(got, []uint64{1001}) || since != 1001 || calls != 11 {
		t.Fatalf("got %v next %d after %d calls", got, since, calls)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if p, err := b.Wait(ctx, f, 0, 0); err != nil || !slices.Equal(seqs(p.Events), []uint64{1001}) {
		t.Fatalf("Wait across the scan cap: %v %v", seqs(p.Events), err)
	}
}

// TestGapSumWhileFollowingAllSessions is 01-BUS-03: a follower of the all-sessions view over interleaved,
// overflowing rings accounts for every event exactly once: received + summed Dropped == published.
func TestGapSumWhileFollowingAllSessions(t *testing.T) {
	b := New(Config{MaxEvents: 8})
	rng := rand.New(rand.NewPCG(5, 6))
	var received, dropped, since uint64
	for range 3000 {
		for range rng.IntN(40) {
			b.Publish(Event{Session: fmt.Sprintf("s%d", rng.IntN(3))})
		}
		p := b.Read(Filter{Session: AllSessions}, since, rng.IntN(5)+1)
		received += uint64(len(p.Events))
		if p.Gap != nil {
			dropped += p.Gap.Dropped
			if len(p.Events) > 0 && p.Gap.Oldest != p.Events[0].Seq {
				t.Fatalf("gap oldest %d, first event %d", p.Gap.Oldest, p.Events[0].Seq)
			}
		}
		since = p.Next
	}
	for {
		p := b.Read(Filter{Session: AllSessions}, since, MaxReadLimit)
		received += uint64(len(p.Events))
		if p.Gap != nil {
			dropped += p.Gap.Dropped
		}
		since = p.Next
		if !p.More {
			break
		}
	}
	if received+dropped != b.Head() {
		t.Fatalf("received %d + dropped %d != published %d", received, dropped, b.Head())
	}
}

// TestGapOldestWithReapedLoss checks Gap.Oldest when the only loss is in a released session: it is the
// oldest retained event the read resumes from, not Head()+1.
func TestGapOldestWithReapedLoss(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	b := New(Config{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	b.Publish(Event{Session: "s_live", Type: "a"}) // 1
	b.Publish(Event{Session: "s_gone", Type: "a"}) // 2
	b.Publish(Event{Session: "s_live", Type: "a"}) // 3
	b.CloseSession("s_gone")
	mu.Lock()
	now = now.Add(2 * DefaultClosedRetention)
	mu.Unlock()
	p := b.Read(Filter{Session: AllSessions}, 0, 0)
	if p.Gap == nil || *p.Gap != (Gap{Oldest: 1, Dropped: 1}) || !slices.Equal(seqs(p.Events), []uint64{1, 3}) {
		t.Fatalf("got %v gap %+v", seqs(p.Events), p.Gap)
	}
}

// TestCloseBeforeFirstPublish checks that closing a session before its first event still releases a ring
// created later by a publish, on the original schedule.
func TestCloseBeforeFirstPublish(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	b := New(Config{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	b.CloseSession("s_early")
	b.Publish(Event{Session: "s_early", Type: "a"})
	mu.Lock()
	now = now.Add(DefaultClosedRetention + time.Second)
	mu.Unlock()
	p := b.Read(Filter{Session: "s_early"}, 0, 0)
	b.mu.Lock()
	_, alive := b.rings["s_early"]
	b.mu.Unlock()
	if alive || len(p.Events) != 0 || p.Gap == nil || p.Gap.Dropped != 1 {
		t.Fatalf("ring alive %v, events %v, gap %+v", alive, seqs(p.Events), p.Gap)
	}
	// A close with no event at all leaves nothing behind.
	b.CloseSession("s_never")
	mu.Lock()
	now = now.Add(2 * DefaultClosedRetention)
	mu.Unlock()
	b.Head()
	b.Read(Filter{}, 0, 0)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.rings["s_never"]; ok || b.closing != 0 || len(b.dead) != 1 {
		t.Fatalf("rings %d closing %d dead %d", len(b.rings), b.closing, len(b.dead))
	}
}

const secret = "s3cr3t"

func masker(e Event) (Event, bool) {
	e.Data = bytes.ReplaceAll(e.Data, []byte(secret), []byte("[secret:PW]"))
	return e, true
}

// TestMaskingTransformer is 01-BUS-04: with a masking transformer registered, a secret value published in
// event data is never found in any ring, subscriber, ReadSince or Wait result. A transformer that panics
// (with the secret in its panic value) drops the event and publishes events.transform_error without it.
func TestMaskingTransformer(t *testing.T) {
	b := New(Config{})
	b.AddTransformer(masker)
	b.AddTransformer(func(e Event) (Event, bool) {
		if e.Type == "boom" {
			panic("leaking " + secret)
		}
		return e, e.Type != "drop.me"
	})
	sub := b.Subscribe(Filter{Session: AllSessions}, 100)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waited := make(chan Page, 1)
	go func() {
		p, _ := b.Wait(ctx, Filter{Session: AllSessions}, 0, MaxReadLimit)
		waited <- p
	}()

	buf := []byte(`{"value":"` + secret + `","url":"https://app.test/?pw=` + secret + `"}`)
	var want []uint64
	for _, s := range []string{"s_a", "s_b", ""} {
		want = append(want, b.Publish(Event{Session: s, Tab: "t1", Type: "vault.used", Data: buf}))
	}
	if seq := b.Publish(Event{Session: "s_a", Type: "boom", Data: buf}); seq != 0 {
		t.Fatalf("panicking transformer: Publish = %d, want 0", seq)
	}
	if seq := b.Publish(Event{Session: "s_a", Type: "drop.me", Data: buf}); seq != 0 {
		t.Fatalf("dropping transformer: Publish = %d, want 0", seq)
	}
	copy(buf, `{"value":"`+secret) // the caller reusing its buffer must not affect stored events

	check := func(where string, evs []Event) {
		t.Helper()
		for _, e := range evs {
			raw, _ := json.Marshal(e)
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("%s: secret found in %s", where, raw)
			}
		}
	}
	p := b.Read(Filter{Session: AllSessions}, 0, MaxReadLimit)
	check("Read", p.Events)
	if len(p.Events) != 4 {
		t.Fatalf("stored %d events, want 3 masked + 1 transform_error", len(p.Events))
	}
	for i, seq := range want {
		if p.Events[i].Seq != seq || !bytes.Contains(p.Events[i].Data, []byte("[secret:PW]")) {
			t.Fatalf("event %d not masked: %s", seq, p.Events[i].Data)
		}
	}
	te := p.Events[3]
	if te.Type != TypeTransformError || te.Session != "s_a" || string(te.Data) != `{"type":"boom","transformer":1}` {
		t.Fatalf("transform_error = %+v %s", te, te.Data)
	}

	b.mu.Lock()
	for id, r := range b.rings {
		for i := 0; i < r.n; i++ {
			if bytes.Contains(r.at(i).Data, []byte(secret)) {
				b.mu.Unlock()
				t.Fatalf("secret stored in ring %q", id)
			}
		}
	}
	b.mu.Unlock()

	var got []Event
	for len(got) < 4 {
		got = append(got, <-sub.C())
	}
	check("subscriber", got)
	sub.Close()
	check("Wait", (<-waited).Events)
}

// TestWait checks the long-poll: non-matching events do not end the wait, the result carries only matching
// events and a cursor covering everything seen, and a cancelled context ends the wait.
func TestWait(t *testing.T) {
	b := New(Config{})
	b.Publish(Event{Session: "s", Type: "tab.opened"}) // 1, before the cursor
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		p   Page
		err error
	}
	done := make(chan res, 1)
	go func() {
		p, err := b.Wait(ctx, Filter{Session: "s", Types: []string{"dialog.*"}}, 1, 0)
		done <- res{p, err}
	}()
	b.Publish(Event{Session: "s", Type: "tab.opened"})    // 2, not matching
	b.Publish(Event{Session: "x", Type: "dialog.opened"}) // 3, other session
	b.Publish(Event{Session: "s", Type: "dialog.opened"}) // 4, matching
	r := <-done
	if r.err != nil || !slices.Equal(seqs(r.p.Events), []uint64{4}) || r.p.Next != 4 {
		t.Fatalf("Wait = %v next %d err %v", seqs(r.p.Events), r.p.Next, r.err)
	}

	short, cancelShort := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelShort()
	p, err := b.Wait(short, Filter{Session: "s"}, 4, 0)
	if !errors.Is(err, context.DeadlineExceeded) || len(p.Events) != 0 || p.Next != 4 {
		t.Fatalf("timed out Wait = %v next %d err %v", seqs(p.Events), p.Next, err)
	}
}

// TestClose checks shutdown: subscriptions and waiters end with ErrClosed, publishes are ignored, and
// stored events stay readable.
func TestClose(t *testing.T) {
	b := New(Config{})
	b.Publish(Event{Session: "s", Type: "a"})
	sub := b.Subscribe(Filter{Session: AllSessions}, 10)
	errc := make(chan error, 1)
	go func() {
		_, err := b.Wait(context.Background(), Filter{Session: "s"}, 1, 0)
		errc <- err
	}()
	b.Close()
	b.Close()
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Fatalf("Wait after Close: %v", err)
	}
	if _, ok := <-sub.C(); ok {
		t.Fatal("subscription channel still open")
	}
	if !errors.Is(sub.Err(), ErrClosed) || action.CodeOf(sub.Err()) != CodeClosed {
		t.Fatalf("sub.Err = %v", sub.Err())
	}
	if seq := b.Publish(Event{Session: "s", Type: "a"}); seq != 0 {
		t.Fatalf("Publish after Close = %d", seq)
	}
	if late := b.Subscribe(Filter{}, 1); !errors.Is(late.Err(), ErrClosed) {
		t.Fatalf("Subscribe after Close: %v", late.Err())
	}
	if p := b.Read(Filter{Session: "s"}, 0, 0); len(p.Events) != 1 {
		t.Fatalf("Read after Close: %v", seqs(p.Events))
	}
}

// TestSubscribeReplay checks the replay-then-stream pattern with Start: no gap and no duplicate at the seam.
func TestSubscribeReplay(t *testing.T) {
	b := New(Config{})
	for range 5 {
		b.Publish(Event{Session: "s", Type: "a"})
	}
	sub := b.Subscribe(Filter{Session: "s"}, 10)
	defer sub.Close()
	b.Publish(Event{Session: "s", Type: "a"}) // 6
	if sub.Start() != 5 {
		t.Fatalf("Start = %d, want 5", sub.Start())
	}
	var got []uint64
	since := uint64(2)
	for since < sub.Start() {
		p := b.Read(Filter{Session: "s"}, since, 1)
		for _, e := range p.Events {
			if e.Seq <= sub.Start() {
				got = append(got, e.Seq)
			}
		}
		since = min(p.Next, sub.Start())
	}
	got = append(got, (<-sub.C()).Seq)
	if !slices.Equal(got, []uint64{3, 4, 5, 6}) {
		t.Fatalf("replay+live = %v", got)
	}
	if sub.Err() != nil {
		t.Fatalf("Err = %v", sub.Err())
	}
}

// TestEventStamps checks that Seq and TS are assigned by the bus and that the envelope marshals as expected.
func TestEventStamps(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 8_000_000, time.UTC)
	b := New(Config{Now: func() time.Time { return at }})
	seq := b.Publish(Event{Seq: 99, TS: time.Unix(1, 0), Session: "s_a", Tab: "t3", Type: "tab.opened", Data: json.RawMessage(`{"url":"https://app.test"}`)})
	evs, _, _ := b.ReadSince(Filter{Session: "s_a"}, 0, 0)
	if seq != 1 || evs[0].Seq != 1 || !evs[0].TS.Equal(at) {
		t.Fatalf("stamps = %d %v", evs[0].Seq, evs[0].TS)
	}
	raw, _ := json.Marshal(evs[0])
	want := `{"seq":1,"session":"s_a","tab":"t3","type":"tab.opened","ts":"2026-03-04T05:06:07.008Z","data":{"url":"https://app.test"}}`
	if string(raw) != want {
		t.Fatalf("json = %s\nwant %s", raw, want)
	}
}
