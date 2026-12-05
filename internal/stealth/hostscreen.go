package stealth

import (
	"context"
	"sync"
	"time"
)

// hostScreenTTL is how long a read of the real display is reused: a display
// can be plugged in or the lid closed, but sessions start in bursts.
const hostScreenTTL = 30 * time.Second

// hostScreenTimeout bounds one read of the real display.
const hostScreenTimeout = 3 * time.Second

var hostScreenCache struct {
	mu   sync.Mutex
	at   time.Time
	s    Screen
	ok   bool
	read func(context.Context) (Screen, bool) // readHostScreen; replaced in tests
}

// HostScreen returns the primary display of this machine as a visible
// browser on it reports it (CSS pixels, available area below the menu bar
// and above the Dock), when it can be read before the browser starts; ok
// is false otherwise (no display, or a system this is not implemented on).
// A headful launch derives its persona's window from it, so the window the
// persona describes is the one the browser opens: a real Chrome moves and
// shrinks a window that does not fit inside the available area.
func HostScreen(ctx context.Context) (Screen, bool) {
	c := &hostScreenCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < hostScreenTTL {
		return c.s, c.ok
	}
	read := c.read
	if read == nil {
		read = readHostScreen
	}
	rctx, cancel := context.WithTimeout(ctx, hostScreenTimeout)
	defer cancel()
	s, ok := read(rctx)
	if ok && checkScreen(s) != nil {
		ok = false
	}
	if ok {
		s.Observed = true
	} else {
		s = Screen{}
	}
	c.s, c.ok, c.at = s, ok, time.Now()
	return s, ok
}
