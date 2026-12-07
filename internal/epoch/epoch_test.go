package epoch

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestFreshUntilAChange(t *testing.T) {
	c := New()
	before := c.Now()
	if before == 0 {
		t.Fatal("a clock's first stamp is zero: an unstamped thing would pass as fresh")
	}
	if !c.Fresh(before) {
		t.Fatal("a thing stamped now is not fresh")
	}
	if c.Fresh(0) {
		t.Fatal("a thing nobody stamped is fresh")
	}
	end := c.Begin()
	if c.Fresh(before) {
		t.Fatal("a thing from before a change is fresh while the change is under way")
	}
	during := c.Now()
	if c.Fresh(during) {
		t.Fatal("a thing captured while a change is under way is fresh")
	}
	end()
	if c.Fresh(before) || c.Fresh(during) {
		t.Fatal("a thing from before or during a change is fresh after it")
	}
	after := c.Now()
	if !c.Fresh(after) {
		t.Fatal("a thing captured after a change is not fresh")
	}
	if after <= during || during <= before {
		t.Fatalf("stamps do not grow: %d, %d, %d", before, during, after)
	}

	// No clock at all counts nothing and shows everything: a part that is given none works
	// as it did before there was one.
	var none *Clock
	if none.Now() != 0 || !none.Fresh(0) || !none.Fresh(7) {
		t.Fatal("a nil clock does not count nothing and show everything")
	}
	none.Begin()()
}

func TestEndCountsOnce(t *testing.T) {
	c := New()
	before := c.Now()
	end := c.Begin()
	end()
	n := c.Now()
	end()
	if c.Now() != n {
		t.Fatal("ending a change twice moved the clock twice")
	}
	if !c.Fresh(n) || c.Fresh(before) {
		t.Fatal("after the change ended, the clock is not at rest or a stamp from before it is fresh")
	}
}

func TestOverlappingChanges(t *testing.T) {
	c := New()
	end1 := c.Begin()
	end2 := c.Begin()
	mid := c.Now()
	end1()
	if c.Fresh(c.Now()) {
		t.Fatal("the clock came to rest while a second change was under way")
	}
	if c.Now() != mid {
		t.Fatal("the stamp moved between two overlapping changes")
	}
	end2()
	if !c.Fresh(c.Now()) || c.Fresh(mid) {
		t.Fatal("after the last change ended, new stamps are not fresh or old ones are")
	}
}

// A stamp read at any moment is never fresh once any change began after it, whatever the
// interleaving: readers and changes race here and the race detector watches.
func TestConcurrentChanges(t *testing.T) {
	c := New()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 500 {
				s := c.Now()
				end := c.Begin()
				if c.Fresh(s) {
					t.Error("a stamp from before a change is fresh during it")
				}
				end()
				if c.Fresh(s) {
					t.Error("a stamp from before a change is fresh after it")
				}
			}
		})
	}
	wg.Wait()
	if n := c.Now(); n&1 != 0 || !c.Fresh(n) {
		t.Fatalf("the clock did not come to rest: %d", n)
	}
}

// What a call stores of its arguments carries the count read when the call began: a change
// during the call leaves it stale, and a stamp from the future is not believed.
func TestStampCarriedByACall(t *testing.T) {
	c := New()
	began := c.Now()
	ctx := With(context.Background(), began)
	if got := c.From(ctx); got != began || !c.Fresh(got) {
		t.Fatalf("with no change, the call's stamp is %d (fresh %v), want %d", got, c.Fresh(got), began)
	}
	c.Begin()()
	if got := c.From(ctx); got != began || c.Fresh(got) {
		t.Fatalf("after a change during the call, what it stores is stamped %d (fresh %v), want the stale %d", got, c.Fresh(got), began)
	}
	if got := c.From(context.Background()); got != c.Now() || !c.Fresh(got) {
		t.Fatalf("a call that carries no stamp is stamped %d, want now (%d)", got, c.Now())
	}
	if got := c.From(With(context.Background(), 1<<40)); got != c.Now() {
		t.Fatalf("a stamp from the future was believed: %d", got)
	}
	// The line that tells an agent of it names a number and a kind, nothing else.
	if one, many := Note(1, "request"), Note(3, "console line"); !strings.HasPrefix(one, "1 earlier request not shown") ||
		!strings.HasPrefix(many, "3 earlier console lines not shown") || !strings.Contains(many, "no longer available to agents") {
		t.Fatalf("notes: %q, %q", one, many)
	}
}
