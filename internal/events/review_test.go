package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Independent review tests for the event bus.

// TestReviewEdgeInputs: zero config, negative limits/buffers, nil filter fields, closed bus, nil transformer.
func TestReviewEdgeInputs(t *testing.T) {
	b := New(Config{MaxEvents: -1, MaxBytes: -5, ClosedRetention: -1})
	b.AddTransformer(nil)
	b.Publish(Event{})
	b.Publish(Event{Session: "s", Data: json.RawMessage{}})
	for _, lim := range []int{-100, -1, 0, 1, 1 << 30} {
		p := b.Read(Filter{Session: AllSessions, Types: nil}, 0, lim)
		want := 2
		if lim == 1 {
			want = 1
		}
		if len(p.Events) != want || p.Gap != nil {
			t.Fatalf("limit %d: %v %+v", lim, seqs(p.Events), p.Gap)
		}
	}
	sub := b.Subscribe(Filter{Session: AllSessions}, -3)
	b.Publish(Event{Type: "x"})
	if e := <-sub.C(); e.Seq != 3 {
		t.Fatalf("seq %d", e.Seq)
	}
	sub.Close()
	sub.Close()
	b.CloseSession("")
	b.CloseSession("nope")
	b.OpenSession("nope")
	b.Close()
	if b.Publish(Event{}) != 0 {
		t.Fatal("publish after close")
	}
	p, err := b.Wait(context.Background(), Filter{Session: "zzz"}, 99, 0)
	if err != nil || p.Gap == nil {
		t.Fatalf("future cursor on closed bus: %+v %v", p, err)
	}
	b.CloseSession("s") // after Close
	if _, err := b.Wait(context.Background(), Filter{}, b.Head(), 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("err %v", err)
	}
	// Tiny rings.
	c := New(Config{MaxEvents: 1})
	for range 5 {
		c.Publish(Event{Session: "s"})
	}
	if p := c.Read(Filter{Session: "s"}, 0, 0); len(p.Events) != 1 || p.Gap == nil || p.Gap.Dropped != 4 || p.Gap.Oldest != 5 {
		t.Fatalf("%v %+v", seqs(p.Events), p.Gap)
	}
}

// TestReviewSlowSubscriberNeverBlocksPublish: nobody reads from subscribers; Publish must complete.
func TestReviewSlowSubscriberNeverBlocksPublish(t *testing.T) {
	b := New(Config{})
	for range 20 {
		b.Subscribe(Filter{Session: AllSessions}, 1)
	}
	done := make(chan struct{})
	go func() {
		for range 10000 {
			b.Publish(Event{Session: "s", Type: "a"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Publish blocked by stalled subscribers")
	}
}

// TestReviewLagResumeNoLossNoDup: subscribers with tiny buffers and consumers that stall randomly; for each,
// channel events plus ReadSince(LaggedError.Next) must be exactly the matching events, once each, in order.
func TestReviewLagResumeNoLossNoDup(t *testing.T) {
	b := New(Config{MaxEvents: 1 << 16})
	const total = 20000
	f := Filter{Session: AllSessions, Types: []string{"keep.*"}}
	type res struct {
		got []uint64
		err error
	}
	const nsub = 8
	out := make(chan res, nsub)
	pubDone := make(chan struct{})
	var ready sync.WaitGroup
	for i := range nsub {
		ready.Add(1)
		sub := b.Subscribe(f, 1+i*3)
		ready.Done()
		go func() {
			var got []uint64
			n := 0
			for e := range sub.C() {
				got = append(got, e.Seq)
				if n++; n%7 == i {
					time.Sleep(50 * time.Microsecond)
				}
			}
			err := sub.Err()
			var le *LaggedError
			if errors.As(err, &le) {
				<-pubDone
				cur := le.Next
				for {
					p := b.Read(f, cur, 50)
					for _, e := range p.Events {
						got = append(got, e.Seq)
					}
					cur = p.Next
					if !p.More {
						break
					}
				}
			}
			out <- res{got, err}
		}()
	}
	ready.Wait()
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range total / 4 {
				typ := "keep.a"
				if i%3 == 0 {
					typ = "skip.b"
				}
				b.Publish(Event{Session: fmt.Sprintf("s%d", g), Type: typ})
			}
		}()
	}
	wg.Wait()
	close(pubDone)
	b.Close()
	// Read everything by paging (Close keeps reads working).
	var all []uint64
	for cur := uint64(0); ; {
		p := b.Read(f, cur, MaxReadLimit)
		all = append(all, seqs(p.Events)...)
		cur = p.Next
		if !p.More {
			break
		}
	}
	lagged := 0
	for range nsub {
		r := <-out
		var le *LaggedError
		if errors.As(r.err, &le) {
			lagged++
		}
		if !slices.Equal(r.got, all) {
			t.Fatalf("subscriber (err %v): got %d events, want %d (dup/loss/reorder)", r.err, len(r.got), len(all))
		}
	}
	t.Logf("%d of %d subscribers lagged and resumed", lagged, nsub)
}

// TestReviewCursorFollowerWithOverflow: a follower using Wait on a ring much smaller than the stream
// must account for every event: received + sum(gap.Dropped) == published, with single-session view.
func TestReviewCursorFollowerWithOverflow(t *testing.T) {
	followerOverflow(t, 1000, true)
}

// TestReviewGapDroppedExactLongRing checks that Gap.Dropped stays exact on a ring that has evicted far more
// than maxMarks events: a follower that sums Dropped over many reads accounts for exactly what was published.
func TestReviewGapDroppedExactLongRing(t *testing.T) {
	followerOverflow(t, 50000, false)
}

func followerOverflow(t *testing.T, total int, _ bool) {
	b := New(Config{MaxEvents: 64})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var received, dropped uint64
	var last uint64
	done := make(chan error, 1)
	go func() {
		var since uint64
		for since < uint64(total) {
			p, err := b.Wait(ctx, Filter{Session: "s"}, since, 10)
			if err != nil {
				done <- err
				return
			}
			if p.Gap != nil {
				dropped += p.Gap.Dropped
			}
			for _, e := range p.Events {
				if e.Seq <= last {
					done <- fmt.Errorf("seq %d after %d", e.Seq, last)
					return
				}
				last = e.Seq
				received++
			}
			since = p.Next
		}
		done <- nil
	}()
	for range total {
		b.Publish(Event{Session: "s"})
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if received+dropped != uint64(total) {
		t.Fatalf("received %d + dropped %d != %d", received, dropped, total)
	}
}

// TestReviewGapNoDoubleCountWhilePaging checks that with several rings, paging a "*" view with a small limit
// reports each eviction once, on the page whose range covers it, so summed Gap.Dropped equals the real loss.
func TestReviewGapNoDoubleCountWhilePaging(t *testing.T) {
	b := New(Config{MaxEvents: 2})
	for range 3 {
		b.Publish(Event{Session: "A"}) // 1..3, evicts 1
	}
	for range 3 {
		b.Publish(Event{Session: "B"}) // 4..6, evicts 4
	}
	var dropped uint64
	since := uint64(0)
	var got []uint64
	for range 10 {
		p := b.Read(Filter{Session: AllSessions}, since, 1)
		if p.Gap != nil {
			dropped += p.Gap.Dropped
		}
		got = append(got, seqs(p.Events)...)
		since = p.Next
		if !p.More {
			break
		}
	}
	if !slices.Equal(got, []uint64{2, 3, 5, 6}) {
		t.Fatalf("events %v", got)
	}
	if dropped != 2 {
		t.Fatalf("total Gap.Dropped over pages = %d, real loss = 2", dropped)
	}
}

// TestReviewReapReleasesMemory: closed sessions are released after retention, buffers freed, map shrinks,
// tombstones bounded, and cursors still get a gap.
func TestReviewReapReleasesMemory(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	b := New(Config{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }, ClosedRetention: time.Minute})
	n := maxTombstones + 50
	for i := range n {
		b.Publish(Event{Session: fmt.Sprintf("s%d", i), Data: json.RawMessage(`"x"`)})
		b.CloseSession(fmt.Sprintf("s%d", i))
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	b.Publish(Event{Session: "alive"})
	b.mu.Lock()
	rings, dead, closing := len(b.rings), len(b.dead), b.closing
	for _, r := range b.dead {
		if r.buf != nil || r.n != 0 {
			b.mu.Unlock()
			t.Fatal("reaped ring still holds buffer")
		}
	}
	b.mu.Unlock()
	if rings != 1 || dead != maxTombstones || closing != 0 {
		t.Fatalf("rings=%d dead=%d closing=%d", rings, dead, closing)
	}
	p := b.Read(Filter{Session: AllSessions}, 0, 0)
	if p.Gap == nil || p.Gap.Dropped != uint64(n) || len(p.Events) != 1 {
		t.Fatalf("gap %+v events %d", p.Gap, len(p.Events))
	}
	if p := b.Read(Filter{Session: "s0"}, 0, 0); p.Gap == nil || p.Gap.Dropped != 1 {
		t.Fatalf("folded session gap %+v", p.Gap)
	}
}

// TestReviewTransformers: re-entrant Publish from a transformer does not deadlock, concurrent AddTransformer
// is race free, a masker runs before ring and subscriber under concurrency, and transform_error never leaks.
func TestReviewTransformers(t *testing.T) {
	b := New(Config{})
	var inner atomic.Int32
	b.AddTransformer(func(e Event) (Event, bool) {
		if e.Type == "outer" && inner.Add(1) == 1 {
			b.Publish(Event{Session: e.Session, Type: "inner", Data: json.RawMessage(`"hi"`)})
		}
		e.Data = bytes.ReplaceAll(e.Data, []byte("TOPSECRET"), []byte("***"))
		return e, true
	})
	sub := b.Subscribe(Filter{Session: AllSessions}, 100000)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				if g == 0 && i%100 == 0 {
					b.AddTransformer(func(e Event) (Event, bool) { return e, true })
				}
				b.Publish(Event{Session: "s", Type: "outer", Data: json.RawMessage(`{"k":"TOPSECRET"}`)})
			}
		}()
	}
	wg.Wait()
	for _, e := range b.Read(Filter{Session: AllSessions}, 0, MaxReadLimit).Events {
		if bytes.Contains(e.Data, []byte("TOPSECRET")) {
			t.Fatal("secret in ring")
		}
	}
	for len(sub.C()) > 0 {
		if e := <-sub.C(); bytes.Contains(e.Data, []byte("TOPSECRET")) {
			t.Fatal("secret to subscriber")
		}
	}
	sub.Close()
}

// TestReviewConcurrentChaos: publishers, closers, subscribers (subscribe/close churn), waiters, readers and
// session open/close all at once under -race; afterwards the global order is intact.
func TestReviewConcurrentChaos(t *testing.T) {
	b := New(Config{MaxEvents: 100, ClosedRetention: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 5000 {
				s := fmt.Sprintf("s%d", i%7)
				b.Publish(Event{Session: s, Tab: "t1", Type: "x.y"})
				if i%50 == 0 {
					b.CloseSession(s)
				}
				if i%75 == 0 {
					b.OpenSession(s)
				}
				_ = g
			}
		}()
	}
	var churn sync.WaitGroup
	for range 3 {
		churn.Add(1)
		go func() {
			defer churn.Done()
			for ctx.Err() == nil {
				s := b.Subscribe(Filter{Session: AllSessions}, 4)
				for range 3 {
					select {
					case <-s.C():
					default:
					}
				}
				s.Close()
				_ = s.Err()
			}
		}()
		churn.Add(1)
		go func() {
			defer churn.Done()
			var since uint64
			for ctx.Err() == nil {
				c2, c := context.WithTimeout(ctx, time.Millisecond)
				p, _ := b.Wait(c2, Filter{Session: AllSessions, Types: []string{"x.*"}}, since, 7)
				c()
				if p.Next < since {
					t.Errorf("cursor regressed %d -> %d", since, p.Next)
					return
				}
				prev := uint64(0)
				for _, e := range p.Events {
					if e.Seq <= prev || e.Seq <= since && p.Gap == nil {
						t.Errorf("order/dup: %d after %d (since %d)", e.Seq, prev, since)
						return
					}
					prev = e.Seq
				}
				since = p.Next
			}
		}()
	}
	wg.Wait()
	cancel()
	churn.Wait()
	if b.Head() != 20000 {
		t.Fatalf("head %d", b.Head())
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subs) != 0 {
		t.Fatalf("leaked %d subscriptions", len(b.subs))
	}
}

// TestReviewGlobEdgeCases cross-checks the glob matcher against a naive implementation.
func TestReviewGlobEdgeCases(t *testing.T) {
	naive := func(p, s string) bool {
		var rec func(i, j int) bool
		rec = func(i, j int) bool {
			if i == len(p) {
				return j == len(s)
			}
			if p[i] == '*' {
				for k := j; k <= len(s); k++ {
					if rec(i+1, k) {
						return true
					}
				}
				return false
			}
			return j < len(s) && p[i] == s[j] && rec(i+1, j+1)
		}
		return rec(0, 0)
	}
	alpha := []string{"", "a", "b", "ab", "aab", "abab", "a.b", "aba", "ba"}
	pats := []string{"a*", "*a", "a*a", "a*b*a", "*a*a*", "ab*ab", "a**b", "*b*", "aa*", "*.b", "a*b*b"}
	for _, p := range pats {
		for _, s := range alpha {
			g := compileGlob(p)
			if g.match(s) != naive(p, s) {
				t.Errorf("glob %q vs %q: got %v", p, s, g.match(s))
			}
		}
	}
}

// TestReviewWaitReleasesOnCancel: many waiters, cancel all, no goroutine stays blocked.
func TestReviewWaitReleasesOnCancel(t *testing.T) {
	b := New(Config{})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = b.Wait(ctx, Filter{Session: "s"}, 0, 0) }()
	}
	time.Sleep(20 * time.Millisecond) // only to let waiters park; correctness does not depend on it
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waiters stuck")
	}
}
