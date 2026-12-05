package stealth

import (
	"context"
	"testing"
	"time"
)

// HostScreen reads the display once per TTL, marks it observed, and treats
// an implausible reading as no reading.
func TestHostScreenCache(t *testing.T) {
	c := &hostScreenCache
	c.mu.Lock()
	saved := c.read
	c.at = time.Time{}
	reads := 0
	next := Screen{Width: 1710, Height: 1107, AvailWidth: 1710, AvailHeight: 993, AvailTop: 34, DPR: 2, ColorDepth: 30}
	c.read = func(context.Context) (Screen, bool) { reads++; return next, true }
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.read, c.at = saved, time.Time{}
		c.mu.Unlock()
	})

	s, ok := HostScreen(context.Background())
	if !ok || !s.Observed || s.Width != 1710 || s.AvailTop != 34 {
		t.Fatalf("got %+v %v", s, ok)
	}
	if _, ok := HostScreen(context.Background()); !ok || reads != 1 {
		t.Errorf("read %d times within the TTL", reads)
	}
	c.mu.Lock()
	c.at = time.Now().Add(-2 * hostScreenTTL)
	next = Screen{Width: 100, Height: 100}
	c.mu.Unlock()
	if s, ok := HostScreen(context.Background()); ok || reads != 2 || s != (Screen{}) {
		t.Errorf("an implausible display was accepted: %+v %v (%d reads)", s, ok, reads)
	}
}
