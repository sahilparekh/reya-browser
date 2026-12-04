package events

import "sync"

// Cursors remembers, per caller and session, the last event seq that caller has seen. The agent surface uses
// it to attach "events since your last call" to each response. Cursors live in memory only; after a daemon
// restart every caller starts fresh. The zero value is not usable; call NewCursors.
type Cursors struct {
	mu sync.Mutex
	m  map[string]map[string]uint64 // clientID -> session -> seq
}

// NewCursors returns an empty cursor table.
func NewCursors() *Cursors {
	return &Cursors{m: make(map[string]map[string]uint64)}
}

// Get returns the stored cursor for clientID in session, and false if none was stored yet.
func (c *Cursors) Get(clientID, session string) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seq, ok := c.m[clientID][session]
	return seq, ok
}

// Advance moves the cursor for clientID in session forward to seq. A seq at or behind the stored cursor is
// ignored, so concurrent callers can never move a cursor backwards and replay events.
func (c *Cursors) Advance(clientID, session string, seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.m[clientID]
	if s == nil {
		s = make(map[string]uint64)
		c.m[clientID] = s
	}
	if cur, ok := s[session]; !ok || seq > cur {
		s[session] = seq
	}
}

// Forget drops every cursor of clientID, for example when its connection ends.
func (c *Cursors) Forget(clientID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, clientID)
}

// ForgetSession drops every caller's cursor for session, for example when the session is removed.
func (c *Cursors) ForgetSession(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, s := range c.m {
		delete(s, session)
		if len(s) == 0 {
			delete(c.m, id)
		}
	}
}
