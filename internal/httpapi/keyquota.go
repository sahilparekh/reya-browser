package httpapi

import (
	"context"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/cluster"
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
	streams map[string]int // by key id, or by tenant for a front key
	fronts  map[string]int // streams of each front key, all tenants
	keyed   int            // streams of all keys
	gens    map[string]*keyGen
}

type keyGen struct {
	gen    int
	ctx    context.Context
	cancel context.CancelFunc
}

func newKeyQuota() *keyQuota {
	return &keyQuota{streams: map[string]int{}, fronts: map[string]int{}, gens: map[string]*keyGen{}}
}

// frontLocalReserve is the share of a front key's quota per that its other tenants leave for
// the front's own machine (its local label).
func frontLocalReserve(per int) int { return max(1, per/4) }

// takeStream counts one more stream of a principal, or reports why it may not have one: per is
// the key's share, capacity the service's. A front key's share bounds each of its tenants
// (labels) on its own; together they stay within the keys' part of the service, and its other
// tenants leave a reserve to the front's own machine.
func (q *keyQuota) takeStream(p principal, per, capacity int) (bool, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	id, unit := p.key.ID, p.key.ID
	front := p.key.Restrict.Front
	if front {
		unit = p.tenant()
	}
	if q.streams[unit] >= per {
		if front {
			return false, "this tenant of the front has as many event streams open as it may"
		}
		return false, "this API key has as many event streams open as it may"
	}
	keysCap := capacity - localReserve(capacity)
	if q.keyed >= keysCap {
		return false, "API keys have as many event streams open as they may"
	}
	if front && p.label != cluster.LocalLabel && q.fronts[id]-q.streams[cluster.NodeTenant(id, cluster.LocalLabel)] >= keysCap-frontLocalReserve(per) {
		return false, "the front's tenants have as many event streams open as they may"
	}
	q.streams[unit]++
	if front {
		q.fronts[id]++
	}
	q.keyed++
	return true, ""
}

func (q *keyQuota) releaseStream(p principal) {
	q.mu.Lock()
	defer q.mu.Unlock()
	unit := p.key.ID
	if p.key.Restrict.Front {
		unit = p.tenant()
		if q.fronts[p.key.ID]--; q.fronts[p.key.ID] <= 0 {
			delete(q.fronts, p.key.ID)
		}
	}
	if q.streams[unit]--; q.streams[unit] <= 0 {
		delete(q.streams, unit)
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
