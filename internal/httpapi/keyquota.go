package httpapi

import (
	"context"
	"sync"
)

// Shares of the service's capacity for API keys. Each key gets at most a quarter of the clients
// and event streams (at least one; a key may set its own), and keys together leave a quarter
// (at least one) for this machine's callers. Sessions are shared the same way by the session
// manager.

// keyShare is the default share of one key in a capacity of n.
func keyShare(n int) int { return max(1, n/4) }

// localReserve is what keys together leave for this machine in a capacity of n.
func localReserve(n int) int {
	if n < 2 {
		return 0
	}
	return max(1, n/4)
}

// keyQuota counts what each key holds of the shared capacities, and the contexts its in-flight
// calls run under, per generation of its secret.
type keyQuota struct {
	mu      sync.Mutex
	streams map[string]int
	keyed   int // streams of all keys
	gens    map[string]*keyGen
}

type keyGen struct {
	gen    int
	ctx    context.Context
	cancel context.CancelFunc
}

func newKeyQuota() *keyQuota {
	return &keyQuota{streams: map[string]int{}, gens: map[string]*keyGen{}}
}

// takeStream counts one more stream of a key, or reports why it may not have one: per is the
// key's share, capacity the service's.
func (q *keyQuota) takeStream(id string, per, capacity int) (bool, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.streams[id] >= per {
		return false, "this API key has as many event streams open as it may"
	}
	if q.keyed >= capacity-localReserve(capacity) {
		return false, "API keys have as many event streams open as they may"
	}
	q.streams[id]++
	q.keyed++
	return true, ""
}

func (q *keyQuota) releaseStream(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.streams[id]--; q.streams[id] <= 0 {
		delete(q.streams, id)
	}
	q.keyed--
}

// genContext is the context of a key's calls made with generation gen of its secret: it ends
// when the secret is rotated or the key stops being valid. A call made with a generation older
// than one already seen gets an ended context.
func (q *keyQuota) genContext(id string, gen int) context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	g := q.gens[id]
	switch {
	case g != nil && g.gen == gen:
		return g.ctx
	case g != nil && g.gen > gen:
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	case g != nil:
		g.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	q.gens[id] = &keyGen{gen: gen, ctx: ctx, cancel: cancel}
	return ctx
}

// endGen ends the calls of every generation of a key seen so far.
func (q *keyQuota) endGen(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if g := q.gens[id]; g != nil {
		g.cancel()
		// Remembered, cancelled, so a late call with that generation is cancelled too; a newer
		// generation replaces it.
	}
}

// keyCalls ties a call's cancel to the generation of the secret it was made with. The returned
// function stops watching.
func (s *Server) keyCalls(p principal, cancel context.CancelFunc) func() bool {
	if p.kind != credKey {
		return func() bool { return true }
	}
	return context.AfterFunc(s.auth.quota.genContext(p.key.ID, p.key.Generation), cancel)
}
