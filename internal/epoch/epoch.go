// Package epoch tells what a service captured before it learned a value from what it captured
// after.
//
// A service judges what it captures (a request, a console line, an event, a call's arguments)
// with the values it hides at that moment, and masks it again when it is listed. A thing
// captured before a value was known was judged without it: listed afterwards, the mask would
// label the value in it, and a label on text the agent chose answers a guess. So the service
// counts the changes to the set of values it hides, stamps each thing it keeps with the count
// at the time, and no longer shows an agent a thing whose stamp is not the current count. The
// decision reads the stamp only, never the thing or a value: a thing from before a change is
// hidden whether or not it holds the new value, so that hiding answers nothing.
//
// The rules a user of the clock follows:
//
//   - read the stamp ([Clock.Now]) before the captured thing is judged or masked, never after;
//   - open a change ([Clock.Begin]) before the value is stored where the mask can see it, and
//     end it once it is;
//   - a reader checks [Clock.Fresh] after the last time it masks what it returns, so that a
//     call in flight across a change returns nothing of what it read;
//   - a thing made of parts captured at different times carries the smallest of their stamps
//     (stamps never exceed the count, so the smallest is the count only when all of them are).
//
// Things that are kept are hidden by Fresh, whatever they hold. Things that are live (a
// document a tab still shows, a history entry, a name an agent gave) cannot be hidden that
// way: they are what the agent works with. Those are stamped too, and each value carries the
// count from which it is known ([Clock.Learn]). A live thing from before a value ([Before])
// is shown as ever while it does not hold that value; where it does, it is not one of the
// places the value may be labelled, and the hit is counted like one anywhere else. That
// decision does read the value, so it is only ever taken together with a strike.
package epoch

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// first is the count a clock starts at. It is even and not zero, so that a stamp of zero (a
// thing nobody stamped) is never fresh.
const first = 2

// Clock counts the changes to the set of values a service hides. The count is odd while a
// change is under way and even otherwise. A nil clock counts nothing: every stamp is zero and
// everything is fresh.
type Clock struct {
	mu   sync.Mutex
	open int // changes under way
	n    atomic.Uint64
}

// New returns a clock with no change made.
func New() *Clock {
	c := &Clock{}
	c.n.Store(first)
	return c
}

// Now returns the stamp for a thing captured now.
func (c *Clock) Now() uint64 {
	if c == nil {
		return 0
	}
	return c.n.Load()
}

// Fresh reports whether a thing stamped stamp may be shown to an agent: no value became known
// since it was captured, and none is becoming known now. A thing captured while a change was
// under way is never fresh, since it may have been judged before the value was stored and
// would be masked after.
func (c *Clock) Fresh(stamp uint64) bool {
	if c == nil {
		return true
	}
	n := c.n.Load()
	return stamp == n && n&1 == 0
}

// Begin opens a change: a value is about to become known. Everything stamped so far stops
// being fresh at once. The caller stores the value and then calls end, once; from then on new
// stamps are fresh again. Changes may overlap; the count stays odd until the last one ends.
func (c *Clock) Begin() (end func()) {
	_, end = c.Learn()
	return end
}

// Learn is Begin that also tells since: the count things are stamped with once the change is
// over. The caller keeps it with the value it stores. A thing stamped with a smaller count
// was made before that value was known ([Before]), however many values were learned later.
// A nil clock answers zero: nothing is from before.
func (c *Clock) Learn() (since uint64, end func()) {
	if c == nil {
		return 0, func() {}
	}
	c.mu.Lock()
	if c.open == 0 {
		c.n.Add(1)
	}
	c.open++
	since = c.n.Load() + 1 // the count is odd here, and the next even one ends the change
	c.mu.Unlock()
	var once sync.Once
	return since, func() {
		once.Do(func() {
			c.mu.Lock()
			c.open--
			if c.open == 0 {
				c.n.Add(1)
			}
			c.mu.Unlock()
		})
	}
}

// Before reports whether a thing stamped stamp was made before a value learned at since
// (Learn) was known. It was judged without that value then, so it is no place where the value
// may be labelled now: what it holds of it may be a guess written in advance. A value known
// from the start (since zero) has nothing from before it.
func Before(stamp, since uint64) bool { return stamp < since }

type ctxKey struct{}

// With returns ctx carrying stamp: the count read when the call ctx belongs to began, before
// its arguments were judged. What the call stores of its arguments is stamped with it.
func With(ctx context.Context, stamp uint64) context.Context {
	return context.WithValue(ctx, ctxKey{}, stamp)
}

// From returns the stamp ctx carries (With), or the count now when it carries none. A stamp
// can only be older than the count, so the smaller of the two is returned.
func (c *Clock) From(ctx context.Context) uint64 {
	now := c.Now()
	if s, ok := ctx.Value(ctxKey{}).(uint64); ok && s < now {
		return s
	}
	return now
}

// Note is the one line that tells an agent that n things of a kind ("request", "console
// line", "event", "action") are no longer shown because they were captured before the service
// learned a value it hides. It is the same whatever they held.
func Note(n int, kind string) string {
	if n != 1 {
		kind += "s"
	}
	return fmt.Sprintf("%d earlier %s not shown: captured before a secret was added, changed or provided, they are no longer available to agents", n, kind)
}
