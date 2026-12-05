package cluster

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Events a front publishes about its nodes. They name nodes and carry counts and reasons only;
// they belong to no session, so agents never read them (only the operator's webhooks and
// tools).
const (
	EventNodeUp        = "node.up"
	EventNodeDown      = "node.down"
	EventNodeDraining  = "node.draining"
	EventNodeRestarted = "node.restarted"
)

// Node states.
const (
	StateUnknown = "unknown"
	StateUp      = "up"
	StateDown    = "down"
	// StateBroken: the node's key or certificates cannot be read on the front.
	StateBroken = "misconfigured"
)

// Health thresholds: a node goes down after failDown failed checks in a row and comes back
// after riseUp good ones, so a flapping node does not thrash placement.
const (
	failDown   = 2
	riseUp     = 2
	maxBackoff = time.Minute
	tombTTL    = time.Hour
	maxTombs   = 4096
	resyncGap  = time.Second
	pingEvery  = 30 * time.Second
	// pendingTTL: a session learnt by name only (from a call's answer) that no health check
	// confirms in this long is forgotten, so it cannot hold a key's share.
	pendingTTL = 2 * time.Minute
	// defaultNodeClients bounds the node-side clients of one tenant label on one node.
	defaultNodeClients = 64
	// defaultCallLimit bounds a forwarded call whose caller set no deadline.
	defaultCallLimit = 30 * time.Minute
)

// TenantState is what the front knows of a tenant label a node reports.
type TenantState int

const (
	// TenantUnsure: the front cannot tell (its key file cannot be read); nothing is adopted or
	// closed for it.
	TenantUnsure TenantState = iota
	// TenantKnown: the label is the front's own machine or one of its active API keys.
	TenantKnown
	// TenantGone: the label is an API key of the front that was revoked, expired or removed: its
	// sessions on the nodes are closed.
	TenantGone
)

// Options configure a Router.
type Options struct {
	// Store is the node list. Required.
	Store *Store
	// Local lets the front run sessions itself (cluster.local).
	Local bool
	// HealthInterval is how often nodes are checked (cluster.health_interval).
	HealthInterval time.Duration
	// LocalMax is the front's own sessions.max (its capacity when Local).
	LocalMax int
	// LocalFind reports whether a session the caller may see runs on the front.
	LocalFind func(c session.Caller, ref string) bool
	// LocalCount counts the front's own running sessions of a tenant.
	LocalCount func(tenant string) int
	// LocalProfile reports whether a persistent profile exists on the front.
	LocalProfile func(name string) bool
	// Publish sends the front's node events to its event bus; nil drops them.
	Publish func(events.Event)
	// Tenant says whether a label is one of the front's (its API keys' ids). Nil knows only the
	// front's own machine ("local").
	Tenant func(label string) TenantState
	// MaxNodeClients bounds the node-side clients of one tenant label on one node (default 64).
	MaxNodeClients int
	// CallLimit bounds a forwarded call whose caller set no deadline (default 30 minutes).
	CallLimit time.Duration
	Logger    *slog.Logger
}

// Router is a front's routing: nodes and their health, the routing table, placement, and the
// node-side clients of the front's callers. Its zero value is not usable; use New.
type Router struct {
	o   Options
	log *slog.Logger
	met *routerMetrics

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	nodes    map[string]*nodeState
	stamp    string
	loadErr  string
	table    map[string]map[string]*entry // label → session id → entry
	callers  map[string]*callerState      // by lease owner
	reserved map[string]int               // label \x00 lower(name) → creates in flight
	pending  map[string]int               // node → placements in flight
	tombs    map[string]tomb              // label \x00 ref → why it went
	ending   map[string]map[string]bool   // label of an ended key → nodes where its sessions are still to close
	front    string                       // this front's id
	lastSync time.Time
	closed   bool
	endWake  chan struct{}
}

type nodeState struct {
	cfg     Node
	cl      *nodeClient
	state   string
	okRun   int
	failRun int
	lastErr string
	lastOK  time.Time
	info    NodeInfo
	known   bool // info was read at least once
	backoff time.Duration
	wake    chan struct{}
	stop    context.CancelFunc
	added   int // sessions placed since the last check
}

type entry struct {
	at                    time.Time // when it was learnt
	node, id, name, label string
	state                 string
	headless              bool
	profile               string
	paused                string
	waitingSecret         bool
}

type tomb struct {
	why string
	at  time.Time
}

type callerState struct {
	label   string
	curNode string // "" is the front itself
	curName string
	hasCur  bool
	clients map[string]*remoteClient // node → its node-side client
	making  map[string]chan struct{} // node → a client being started (closed when done)
}

type remoteClient struct {
	id   string
	idle time.Duration
	last time.Time
}

// New starts a router over the nodes of o.Store. It reads the store now and again whenever it
// changes, and checks every node in the background until Close.
func New(o Options) (*Router, error) {
	if o.Store == nil {
		return nil, errors.New("cluster: no node store")
	}
	if o.HealthInterval <= 0 {
		o.HealthInterval = 5 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.LocalFind == nil {
		o.LocalFind = func(session.Caller, string) bool { return false }
	}
	if o.LocalCount == nil {
		o.LocalCount = func(string) int { return 0 }
	}
	if o.LocalProfile == nil {
		o.LocalProfile = func(string) bool { return false }
	}
	if o.MaxNodeClients <= 0 {
		o.MaxNodeClients = defaultNodeClients
	}
	if o.CallLimit <= 0 {
		o.CallLimit = defaultCallLimit
	}
	front, err := o.Store.FrontID()
	if err != nil {
		return nil, err
	}
	r := &Router{o: o, log: o.Logger, nodes: map[string]*nodeState{}, table: map[string]map[string]*entry{},
		callers: map[string]*callerState{}, reserved: map[string]int{}, pending: map[string]int{}, tombs: map[string]tomb{},
		ending: map[string]map[string]bool{}, front: front, endWake: make(chan struct{}, 1)}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.met = newRouterMetrics(r)
	if err := r.reload(); err != nil {
		r.cancel()
		return nil, err
	}
	r.wg.Add(3)
	go r.watchStore()
	go r.pinger()
	go r.closer()
	return r, nil
}

// Configured reports whether the data directory has nodes (a front's router is worth starting).
func Configured(s *Store) bool {
	nodes, err := s.Load()
	return err != nil || len(nodes) > 0
}

// Close stops checking nodes and ends the front's node-side clients (the nodes close the sessions
// those clients hold, as a service that stops closes its own; released sessions stay and are
// found again when the front starts).
func (r *Router) Close(ctx context.Context) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	type end struct {
		cl        *nodeClient
		label, id string
	}
	var ends []end
	for _, cs := range r.callers {
		for node, rc := range cs.clients {
			if ns := r.nodes[node]; ns != nil && ns.cl != nil {
				ends = append(ends, end{ns.cl, cs.label, rc.id})
			}
		}
	}
	r.callers = map[string]*callerState{}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range ends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.cl.endClient(ctx, e.label, e.id)
		}()
	}
	wg.Wait()
	r.cancel()
	r.wg.Wait()
	r.mu.Lock()
	for _, ns := range r.nodes {
		if ns.cl != nil {
			ns.cl.close()
		}
	}
	r.mu.Unlock()
}

// LocalEnabled reports whether the front runs sessions itself.
func (r *Router) LocalEnabled() bool { return r.o.Local }

// labelOf is a caller's tenant label: the front's own machine, or its API key's id.
func labelOf(c session.Caller) string {
	if c.Tenant == "" {
		return LocalLabel
	}
	return c.Tenant
}

func refKey(label, ref string) string { return label + "\x00" + strings.ToLower(ref) }

// ---- the node list ----

// watchStore reads the node file again when it changes.
func (r *Router) watchStore() {
	defer r.wg.Done()
	t := time.NewTicker(min(r.o.HealthInterval, 2*time.Second))
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
			if r.o.Store.Stamp() != r.currentStamp() {
				if err := r.reload(); err != nil {
					r.log.Error("the node list cannot be read; the nodes known before are kept", "err", err)
				}
			}
		}
	}
}

func (r *Router) currentStamp() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stamp
}

// reload applies the node file: new nodes start being checked, removed ones stop (their
// sessions are reported closed), changed ones get a new client.
func (r *Router) reload() error {
	stamp := r.o.Store.Stamp()
	nodes, err := r.o.Store.Load()
	if err != nil {
		r.mu.Lock()
		r.loadErr, r.stamp = err.Error(), stamp
		r.mu.Unlock()
		return err
	}
	type built struct {
		cl  *nodeClient
		err error
	}
	clients := map[string]built{}
	for _, n := range nodes {
		key, err := r.o.Store.Key(n.Name)
		var pool *x509.CertPool
		if err == nil {
			pool, err = r.o.Store.CA(n)
		}
		var cl *nodeClient
		if err == nil {
			cl, err = newNodeClient(n, key, r.front, pool)
		}
		clients[n.Name] = built{cl, err}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stamp, r.loadErr = stamp, ""
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.Name] = true
		b := clients[n.Name]
		ns := r.nodes[n.Name]
		if ns != nil && ns.cfg.URL == n.URL && ns.cfg.CA == n.CA && sameKey(ns.cl, b.cl) {
			wasDraining := ns.cfg.Draining
			ns.cfg = n
			if b.cl != nil {
				b.cl.close()
			}
			if n.Draining && !wasDraining {
				r.log.Info("node draining: no new sessions are placed on it", "node", n.Name)
				r.publishLocked(EventNodeDraining, map[string]any{"node": n.Name, "sessions": r.countLocked(n.Name)})
			}
			continue
		}
		if ns != nil {
			// Address, key or certificates changed: a fresh client, the state checked anew.
			ns.stop()
			if ns.cl != nil {
				ns.cl.close()
			}
		}
		nn := &nodeState{cfg: n, cl: b.cl, state: StateUnknown, wake: make(chan struct{}, 1)}
		if ns != nil {
			nn.info, nn.known = ns.info, ns.known
		}
		if b.err != nil {
			nn.state, nn.lastErr = StateBroken, b.err.Error()
			r.log.Error("a node cannot be used: its key or certificates cannot be read", "node", n.Name, "err", b.err)
		}
		r.nodes[n.Name] = nn
		if nn.cl != nil && !r.closed {
			ctx, cancel := context.WithCancel(r.ctx)
			nn.stop = cancel
			r.wg.Add(1)
			go r.watchNode(ctx, nn)
		} else {
			nn.stop = func() {}
		}
	}
	for name, ns := range r.nodes {
		if seen[name] {
			continue
		}
		ns.stop()
		r.endNodeClientsLocked(name, ns.cl)
		delete(r.nodes, name)
		r.dropNodeLocked(name, "its node "+name+" was removed from the front")
		r.log.Info("node removed", "node", name)
	}
	return nil
}

func sameKey(a, b *nodeClient) bool {
	return a != nil && b != nil && a.key == b.key && a.base.String() == b.base.String()
}

// ---- health ----

// watchNode checks one node until ctx ends: at the health interval while it answers, backing
// off up to a minute while it does not.
func (r *Router) watchNode(ctx context.Context, ns *nodeState) {
	defer r.wg.Done()
	for {
		info, err := ns.cl.info(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := r.apply(ns, info, err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-ns.wake:
			t.Stop()
		}
	}
}

// checkSoon asks for a node's check now (after a call to it failed, or it created a session).
func (ns *nodeState) checkSoon() {
	select {
	case ns.wake <- struct{}{}:
	default:
	}
}

// apply records a check's outcome and returns when to check next.
func (r *Router) apply(ns *nodeState, info NodeInfo, err error) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodes[ns.cfg.Name] != ns {
		return r.o.HealthInterval
	}
	name := ns.cfg.Name
	if err != nil {
		r.met.health.Inc(name, "failed")
		ns.failRun++
		ns.okRun = 0
		ns.lastErr = err.Error()
		if ns.state != StateDown && ns.failRun >= failDown {
			ns.state = StateDown
			r.log.Warn("node down: it does not answer the front", "node", name, "err", ns.lastErr)
			r.publishLocked(EventNodeDown, map[string]any{"node": name, "error": ns.lastErr, "sessions": r.countLocked(name)})
		}
		if ns.backoff == 0 {
			ns.backoff = r.o.HealthInterval
		}
		ns.backoff = min(ns.backoff*2, maxBackoff)
		return ns.backoff
	}
	r.met.health.Inc(name, "ok")
	ns.okRun++
	ns.failRun = 0
	ns.backoff = 0
	ns.lastOK = time.Now()
	ns.lastErr = ""
	restarted := ns.known && ns.info.Instance != "" && ns.info.Instance != info.Instance
	// The first answer of a node in this front's life rebuilds its routes (the front restarted):
	// only then are sessions the front did not see placed taken in.
	adopt := !ns.known
	ns.info, ns.known, ns.added = info, true, 0
	if restarted {
		n := r.countLocked(name)
		r.dropNodeLocked(name, "its node "+name+" restarted")
		for _, cs := range r.callers {
			delete(cs.clients, name)
		}
		r.log.Warn("node restarted: the sessions it ran for the front are gone", "node", name, "sessions", n)
		r.publishLocked(EventNodeRestarted, map[string]any{"node": name, "sessions": n})
	}
	r.syncLocked(name, info.Held, adopt)
	switch {
	case ns.state == StateUnknown || ns.state == StateBroken:
		ns.state = StateUp
		r.log.Info("node up", "node", name, "version", info.Version)
		r.publishLocked(EventNodeUp, map[string]any{"node": name, "sessions": len(info.Held)})
	case ns.state == StateDown && ns.okRun >= riseUp:
		ns.state = StateUp
		r.log.Info("node up again", "node", name)
		r.publishLocked(EventNodeUp, map[string]any{"node": name, "sessions": len(info.Held)})
	}
	if ns.state == StateDown {
		return r.o.HealthInterval
	}
	return r.o.HealthInterval
}

// syncLocked makes the table's entries for a node what the node says it holds. Sessions that
// are gone are remembered for a while, so a call naming one says what happened.
//
// A node's report is believed only about the node itself: it never replaces an entry another node
// owns (by id or by name, for that label), it names only labels the front uses, and sessions the
// front did not place are taken in only when adopt (the routes are being rebuilt after the front
// started), never over an existing entry. Ids and names the front learnt from its own calls stay.
func (r *Router) syncLocked(node string, held []HeldSession, adopt bool) {
	now := map[string]bool{}
	for _, h := range held {
		if ValidLabel(h.Label) && h.ID != "" {
			now[h.Label+"\x00"+h.ID] = true
		}
	}
	cutoff := time.Now().Add(-pendingTTL)
	for label, byID := range r.table {
		for id, e := range byID {
			if e.node != node {
				continue
			}
			if strings.HasPrefix(id, "pending:") {
				if e.at.Before(cutoff) {
					delete(byID, id)
				}
				continue
			}
			if !now[label+"\x00"+id] {
				delete(byID, id)
				r.tombLocked(label, e, "it was closed on its node "+node)
			}
		}
	}
	for _, h := range held {
		if !ValidLabel(h.Label) || h.ID == "" {
			continue
		}
		state := r.tenantState(h.Label)
		if state == TenantGone {
			r.endLocked(h.Label, node)
			continue
		}
		byID := r.table[h.Label]
		if e := byID[h.ID]; e != nil {
			if e.node != node {
				r.conflictLocked(node, h, "node "+e.node+" runs a session with that id")
				continue
			}
			e.state, e.headless, e.profile, e.paused, e.waitingSecret = h.State, h.Headless, h.Profile, h.Paused, h.WaitingSecret
			continue
		}
		var pend *entry
		conflict := ""
		for id, o := range byID {
			if !strings.EqualFold(o.name, h.Name) {
				continue
			}
			if strings.HasPrefix(id, "pending:") && o.node == node {
				pend = o
				continue
			}
			conflict = "node " + o.node + " runs a session with that name"
		}
		if conflict != "" {
			r.conflictLocked(node, h, conflict)
			continue
		}
		if pend == nil && (!adopt || state != TenantKnown) {
			r.log.Debug("a node reported a session the front did not place; it is not routed", "node", node,
				"label", h.Label, "session", h.ID)
			continue
		}
		if byID == nil {
			byID = map[string]*entry{}
			r.table[h.Label] = byID
		}
		if pend != nil {
			delete(byID, pend.id)
		}
		byID[h.ID] = &entry{at: time.Now(), node: node, id: h.ID, name: h.Name, label: h.Label, state: h.State, headless: h.Headless,
			profile: h.Profile, paused: h.Paused, waitingSecret: h.WaitingSecret}
	}
}

// tenantState is what the front knows of a label.
func (r *Router) tenantState(label string) TenantState {
	if label == LocalLabel {
		return TenantKnown
	}
	if r.o.Tenant == nil {
		return TenantUnsure
	}
	return r.o.Tenant(label)
}

// conflictLocked records a node's claim the front does not believe.
func (r *Router) conflictLocked(node string, h HeldSession, why string) {
	r.met.conflicts.Inc(node)
	r.log.Warn("a node claims a session the front routes elsewhere; the claim is ignored", "node", node,
		"label", h.Label, "session", h.ID, "why", why)
}

// dropNodeLocked removes every entry of a node, remembering why.
func (r *Router) dropNodeLocked(node, why string) {
	for label, byID := range r.table {
		for id, e := range byID {
			if e.node == node {
				delete(byID, id)
				r.tombLocked(label, e, why)
			}
		}
	}
}

func (r *Router) tombLocked(label string, e *entry, why string) {
	if len(r.tombs) >= maxTombs {
		cut := time.Now().Add(-tombTTL)
		for k, t := range r.tombs {
			if t.at.Before(cut) || len(r.tombs) >= maxTombs {
				delete(r.tombs, k)
			}
		}
	}
	t := tomb{why: why, at: time.Now()}
	if !strings.HasPrefix(e.id, "pending:") {
		r.tombs[refKey(label, e.id)] = t
	}
	r.tombs[refKey(label, e.name)] = t
}

func (r *Router) countLocked(node string) int {
	n := 0
	for _, byID := range r.table {
		for _, e := range byID {
			if e.node == node {
				n++
			}
		}
	}
	return n
}

func (r *Router) publishLocked(typ string, data map[string]any) {
	if r.o.Publish == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte(`{}`)
	}
	go r.o.Publish(events.Event{Type: typ, Data: b})
}

// resync checks every node now, at most once a second: a call that names a session the table
// does not know may name one a node made a moment ago.
func (r *Router) resync(ctx context.Context) {
	r.mu.Lock()
	if time.Since(r.lastSync) < resyncGap {
		r.mu.Unlock()
		return
	}
	r.lastSync = time.Now()
	var up []*nodeState
	for _, ns := range r.nodes {
		if ns.cl != nil && ns.state == StateUp {
			up = append(up, ns)
		}
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, ns := range up {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info, err := ns.cl.info(ctx)
			if ctx.Err() == nil {
				r.apply(ns, info, err)
			}
		}()
	}
	wg.Wait()
}

// ---- the routing table ----

// lookup finds a caller's session by id, then by name.
func (r *Router) lookupLocked(label, ref string) *entry {
	byID := r.table[label]
	if e := byID[ref]; e != nil {
		return e
	}
	for _, e := range byID {
		if strings.EqualFold(e.name, ref) {
			return e
		}
	}
	return nil
}

// learnLocked records a session a node answered about, by name (and id when known).
func (r *Router) learnLocked(label, node, name, id string) {
	if name == "" || !ValidLabel(label) {
		return
	}
	byID := r.table[label]
	if byID == nil {
		byID = map[string]*entry{}
		r.table[label] = byID
	}
	if e := r.lookupLocked(label, name); e != nil {
		if e.node == node && id != "" && e.id != id && strings.HasPrefix(e.id, "pending:") {
			delete(byID, e.id)
			e.id = id
			byID[id] = e
		}
		return
	}
	if id == "" {
		id = "pending:" + strings.ToLower(name)
	}
	byID[id] = &entry{at: time.Now(), node: node, id: id, name: name, label: label, state: "ready"}
	delete(r.tombs, refKey(label, name))
	if ns := r.nodes[node]; ns != nil {
		ns.added++
		ns.checkSoon()
	}
}

// Remote reports whether ref names a session of c's that runs on a node.
func (r *Router) Remote(c session.Caller, ref string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ref != "" && r.lookupLocked(labelOf(c), ref) != nil
}

// Where names the node of a session of any tenant, for the front's operator.
func (r *Router) Where(ref string) (string, string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for label := range r.table {
		if e := r.lookupLocked(label, ref); e != nil {
			dash := ""
			if ns := r.nodes[e.node]; ns != nil {
				dash = ns.cfg.DashboardURL
			}
			return e.node, dash, true
		}
	}
	return "", "", false
}

// ---- callers ----

func (r *Router) callerLocked(c session.Caller) *callerState {
	cs := r.callers[c.Owner]
	if cs == nil {
		cs = &callerState{label: labelOf(c), clients: map[string]*remoteClient{}, making: map[string]chan struct{}{}}
		r.callers[c.Owner] = cs
	}
	return cs
}

// Disconnect ends what a caller leaves on the nodes: its node-side clients end, and the nodes
// close the sessions they hold, as the front closes its own for a caller that went away.
func (r *Router) Disconnect(ctx context.Context, c session.Caller) {
	r.mu.Lock()
	cs := r.callers[c.Owner]
	delete(r.callers, c.Owner)
	type end struct {
		cl *nodeClient
		id string
	}
	var ends []end
	if cs != nil {
		for node, rc := range cs.clients {
			if ns := r.nodes[node]; ns != nil && ns.cl != nil {
				ends = append(ends, end{ns.cl, rc.id})
			}
		}
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range ends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.cl.endClient(ctx, cs.label, e.id)
		}()
	}
	wg.Wait()
	if len(ends) > 0 {
		r.resync(ctx)
	}
}

// clientFor returns the caller's node-side client on a node, starting one when needed. One
// start runs at a time per caller and node: concurrent first calls share it, so no client is
// left behind. stale names a client the node no longer knows, to be replaced.
func (r *Router) clientFor(ctx context.Context, c session.Caller, ns *nodeState, stale string) (string, error) {
	node := ns.cfg.Name
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return "", errors.New("the front is stopping")
		}
		cs := r.callerLocked(c)
		if rc := cs.clients[node]; rc != nil && (stale == "" || rc.id != stale) {
			rc.last = time.Now()
			r.mu.Unlock()
			return rc.id, nil
		}
		if ch := cs.making[node]; ch != nil {
			r.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		delete(cs.clients, node)
		if r.labelClientsLocked(cs.label, node) >= r.o.MaxNodeClients {
			r.mu.Unlock()
			return "", &nodeError{action.New(CodeNoNodeAvailable,
				fmt.Sprintf("this caller's key has as many connections to node %s as it may", node),
				"Close clients you no longer use, or retry later.")}
		}
		ch := make(chan struct{})
		cs.making[node] = ch
		label := cs.label
		r.mu.Unlock()
		id, idle, err := ns.cl.newClient(ctx, label, clientName(c.Owner))
		r.mu.Lock()
		if cs.making[node] == ch {
			delete(cs.making, node)
		}
		close(ch)
		if err != nil {
			r.mu.Unlock()
			return "", err
		}
		if r.callers[c.Owner] != cs || r.closed {
			// The caller went away meanwhile: do not leave the client behind.
			r.mu.Unlock()
			go ns.cl.endClient(context.Background(), label, id)
			return "", errors.New("the caller ended")
		}
		cs.clients[node] = &remoteClient{id: id, idle: idle, last: time.Now()}
		r.mu.Unlock()
		return id, nil
	}
}

// labelClientsLocked counts a label's node-side clients on a node, those starting included.
func (r *Router) labelClientsLocked(label, node string) int {
	n := 0
	for _, cs := range r.callers {
		if cs.label != label {
			continue
		}
		if cs.clients[node] != nil {
			n++
		}
		if cs.making[node] != nil {
			n++
		}
	}
	return n
}

// endNodeClientsLocked forgets every node-side client on a node and ends them there (best effort).
func (r *Router) endNodeClientsLocked(node string, cl *nodeClient) {
	type end struct{ label, id string }
	var ends []end
	for _, cs := range r.callers {
		if rc := cs.clients[node]; rc != nil {
			ends = append(ends, end{cs.label, rc.id})
			delete(cs.clients, node)
		}
	}
	if cl == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), clientCallTO)
		defer cancel()
		for _, e := range ends {
			cl.endClient(ctx, e.label, e.id)
		}
		cl.close()
	}()
}

// clientName is the name a node-side client is started with: the front caller's owner id,
// without characters the node rewrites.
func clientName(owner string) string {
	n := strings.Map(func(r rune) rune {
		if r < 0x21 || r == 0x7f || r == ':' {
			return '-'
		}
		return r
	}, "front-"+owner)
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// pinger keeps the callers' node-side clients alive while their callers are: a node ends a
// client that has been idle for its idle timeout, and with it the sessions the client holds.
func (r *Router) pinger() {
	defer r.wg.Done()
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		}
		type ping struct {
			cl          *nodeClient
			owner, node string
			label, id   string
		}
		var due []ping
		r.mu.Lock()
		now := time.Now()
		for owner, cs := range r.callers {
			for node, rc := range cs.clients {
				idle := rc.idle
				if idle <= 0 {
					idle = 15 * time.Minute
				}
				if now.Sub(rc.last) < idle/3 {
					continue
				}
				if ns := r.nodes[node]; ns != nil && ns.cl != nil && ns.state == StateUp {
					due = append(due, ping{ns.cl, owner, node, cs.label, rc.id})
				}
			}
		}
		r.mu.Unlock()
		for _, p := range due {
			known, err := p.cl.pingClient(r.ctx, p.label, p.id)
			r.mu.Lock()
			if cs := r.callers[p.owner]; cs != nil {
				if rc := cs.clients[p.node]; rc != nil && rc.id == p.id {
					switch {
					case !known:
						delete(cs.clients, p.node)
					case err == nil:
						rc.last = time.Now()
					}
				}
			}
			r.mu.Unlock()
		}
	}
}

// ---- placement ----

// want is what a new session asks of its node.
type want struct {
	name     string
	profile  string
	headless *bool
	node     string
	labels   map[string]string
	explicit bool // a session create (the name must be new)
}

type placementKey struct{}

type placement struct {
	node   string
	labels map[string]string
}

// WithPlacement attaches the node a session create asks for (by name, or "local" for the front
// itself) and the labels it needs.
func (r *Router) WithPlacement(ctx context.Context, node string, labels map[string]string) context.Context {
	return context.WithValue(ctx, placementKey{}, placement{node: node, labels: labels})
}

// place picks where a new session goes: "" for the front itself, else a node's name. A node's
// placement is reserved, under the same lock as the checks, until release is called: the
// session's name, a share of the node and a share of the caller's key, so concurrent creates
// cannot pass the limits together.
func (r *Router) place(c session.Caller, w want) (string, func(), *action.Error) {
	node, err := r.pick(c, w)
	if err != nil || node == "" {
		r.mu.Unlock()
		return "", func() {}, err
	}
	release := r.reserveLocked(labelOf(c), node, w.name)
	r.mu.Unlock()
	return node, release, nil
}

// pick is place's choice. It returns with r.mu held.
func (r *Router) pick(c session.Caller, w want) (string, *action.Error) {
	label := labelOf(c)
	r.mu.Lock()
	if err := r.checkLimitsLocked(c, label, w); err != nil {
		return "", err
	}
	if w.node == LocalLabel {
		if !r.o.Local {
			return "", action.New(CodeNoNodeAvailable, "this front runs no browsers itself",
				`Leave "node" out, or name one of the front's nodes.`)
		}
		return "", nil
	}
	if w.node != "" {
		ns := r.nodes[w.node]
		if ns == nil {
			return "", action.New(CodeNoNodeAvailable, "there is no node named "+quote(w.node), `Leave "node" out to let the front choose.`)
		}
		if why := r.unfitLocked(ns, w); why != "" {
			return "", action.New(CodeNoNodeAvailable, "node "+w.node+" cannot take a session: "+why, `Leave "node" out, or retry later.`)
		}
		return w.node, nil
	}
	var holders []string
	if w.profile != "" {
		for name, ns := range r.nodes {
			if slices.Contains(ns.cfg.Profiles, w.profile) || slices.Contains(ns.info.Profiles, w.profile) {
				holders = append(holders, name)
			}
		}
		sort.Strings(holders)
		if len(holders) == 0 && r.o.Local && r.o.LocalProfile(w.profile) {
			return "", nil
		}
	}
	cands := holders
	if len(cands) == 0 {
		for name := range r.nodes {
			cands = append(cands, name)
		}
		sort.Strings(cands)
	}
	best, bestScore := "", 0.0
	reasons := map[string]int{}
	for _, name := range cands {
		ns := r.nodes[name]
		if why := r.unfitLocked(ns, w); why != "" {
			reasons[why]++
			continue
		}
		score := float64(ns.info.Sessions+ns.added+r.pending[name]+1) / float64(ns.cfg.Weight*max(1, r.capacityLocked(ns)))
		if best == "" || score < bestScore {
			best, bestScore = name, score
		}
	}
	if best != "" {
		return best, nil
	}
	if len(holders) > 0 {
		return "", action.New(CodeNoNodeAvailable, fmt.Sprintf("the profile %q lives on %s, which cannot take a session now (%s)",
			w.profile, strings.Join(holders, ", "), reasonText(reasons)), "Retry once that node is up; the profile does not move.")
	}
	if r.o.Local && len(w.labels) == 0 {
		return "", nil
	}
	if len(cands) == 0 {
		return "", action.New(CodeNoNodeAvailable, "the front has no nodes", "Ask the operator to add one (reya-browser node add).")
	}
	return "", action.New(CodeNoNodeAvailable, "no node can take a session: "+reasonText(reasons), "Retry later, or ask the operator.")
}

// unfitLocked says why a node cannot take w now, or "".
func (r *Router) unfitLocked(ns *nodeState, w want) string {
	switch {
	case ns.state == StateBroken:
		return "misconfigured"
	case ns.state != StateUp:
		return "unreachable"
	case ns.cfg.Draining:
		return "draining"
	}
	for k, v := range w.labels {
		if ns.cfg.Labels[k] != v {
			return "no matching labels"
		}
	}
	if w.headless != nil && !*w.headless && !ns.info.Headed {
		return "no window possible"
	}
	if w.headless == nil && !ns.info.HeadlessDefault && !ns.info.Headed {
		return "no window possible"
	}
	held := r.countLocked(ns.cfg.Name) + r.pending[ns.cfg.Name]
	if ns.cfg.MaxSessions > 0 && held >= ns.cfg.MaxSessions {
		return "full"
	}
	if ns.info.Limit > 0 && ns.info.Sessions+ns.added+r.pending[ns.cfg.Name] >= ns.info.Limit {
		return "full"
	}
	return ""
}

func (r *Router) capacityLocked(ns *nodeState) int {
	c := ns.info.Limit
	if ns.cfg.MaxSessions > 0 && (c == 0 || ns.cfg.MaxSessions < c) {
		c = ns.cfg.MaxSessions
	}
	return c
}

func reasonText(m map[string]int) string {
	if len(m) == 0 {
		return "none matches"
	}
	parts := make([]string, 0, len(m))
	for why, n := range m {
		parts = append(parts, fmt.Sprintf("%d %s", n, why))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// checkLimitsLocked applies the caller's API key limits cluster-wide before a session is placed:
// the persistent profiles it may open, and its share of the sessions of every node and the front.
func (r *Router) checkLimitsLocked(c session.Caller, label string, w want) *action.Error {
	if w.explicit && w.name != "" {
		if r.lookupLocked(label, w.name) != nil || r.reserved[refKey(label, w.name)] > 0 {
			return action.New(session.CodeExists, fmt.Sprintf("a session named %q exists", w.name),
				`Use it, or create one with another name.`)
		}
	}
	l := c.Limits
	if l == nil || c.Human {
		return nil
	}
	if w.profile != "" && !l.AllowsProfile(w.profile) {
		return action.New(session.CodeProfileNotAllowed, fmt.Sprintf("this API key may not open the profile %q", w.profile),
			"Leave profile out for a throwaway session, or ask the operator to allow the profile for this key.")
	}
	per := l.MaxSessions
	if per <= 0 {
		total := 0
		if r.o.Local {
			total += r.o.LocalMax
		}
		for _, ns := range r.nodes {
			total += r.capacityLocked(ns)
		}
		per = max(1, total/2)
	}
	n := len(r.table[label]) + r.o.LocalCount(c.Tenant)
	for k, v := range r.reserved {
		if strings.HasPrefix(k, label+"\x00") {
			n += v
		}
	}
	if n >= per {
		return action.New(session.CodeLimit, fmt.Sprintf("this API key may run %d session(s) at once, and %d are open", per, n),
			`Close one of yours with session(action="close", session=…), or reuse one you hold.`)
	}
	return nil
}

func quote(s string) string { return fmt.Sprintf("%q", s) }

// ---- routing ----

// createsImplicitly are the tools that make the caller's default session when they name none and
// it has none, as they do on a single service. Others (events, record, human, secret) never
// make a session on a node.
var createsImplicitly = map[string]bool{
	"open": true, "snapshot": true, "click": true, "fill": true, "act": true, "batch": true, "wait": true,
	"screenshot": true, "read": true, "eval": true, "tabs": true, "dialog": true, "downloads": true,
	"network": true, "console": true,
}

// runsOnFront reports whether a call may be answered from the front's own state when the front
// runs no sessions itself (cluster.local off): only lists, which merge the nodes' answers.
// Everything else (the front's vault, profiles, uploads, recordings, replay library, sessions)
// is never an agent's on such a front.
func runsOnFront(tool, act string) bool {
	return (tool == "session" || tool == "profile") && act == "list"
}

// Route runs a call on the node of its session, or returns nil when it runs on the front. It sees
// calls after the front's own checks (tool lists, guards, argument validation), so a node is
// only ever asked what the caller was allowed to ask. It is the one place that decides what runs
// on the front: with cluster.local off, only runsOnFront calls do.
func (r *Router) Route(ctx context.Context, c session.Caller, tool string, call *tools.Call) *tools.Result {
	var a struct {
		Action   string `json:"action"`
		Name     string `json:"name"`
		Session  string `json:"session"`
		Profile  string `json:"profile"`
		Headless *bool  `json:"headless"`
	}
	_ = json.Unmarshal(call.Args, &a)
	res := r.route(ctx, c, tool, call, a.Action, a.Name, a.Session, a.Profile, a.Headless)
	if res == nil && !r.o.Local && !runsOnFront(tool, a.Action) {
		return tools.ErrorResult(action.New(session.CodeNotFound, "this front runs no sessions itself, and this call names none of yours on its nodes",
			`Name one of your sessions with session=…, or create one with session(action="create").`))
	}
	return res
}

func (r *Router) route(ctx context.Context, c session.Caller, tool string, call *tools.Call, act, name, ref, prof string, headless *bool) *tools.Result {
	label := labelOf(c)
	var target string
	var w *want
	var aerr *action.Error
	switch tool {
	case "session":
		switch act {
		case "list":
			return nil
		case "create":
			p, _ := ctx.Value(placementKey{}).(placement)
			np, err := normProfile(prof)
			if err != nil {
				return nil // the front's own handler refuses it
			}
			if name != "" && r.o.Local && r.o.LocalFind(c, name) {
				return tools.ErrorResult(action.New(session.CodeExists, fmt.Sprintf("a session named %q exists", name),
					"Use it, or create one with another name."))
			}
			w = &want{name: name, profile: np, headless: headless, node: p.node, labels: p.labels, explicit: true}
		case "configure":
			target, w, aerr = r.resolve(ctx, c, label, name, true, nil)
		default:
			target, w, aerr = r.resolve(ctx, c, label, name, false, nil)
		}
	case "profile":
		return r.routeProfile(ctx, c, call, act, name)
	case "open":
		np, err := normProfile(prof)
		if err != nil {
			return nil
		}
		if np != "" || headless != nil {
			wname := ref
			if wname == "" {
				wname = np
			}
			target, w, aerr = r.resolve(ctx, c, label, wname, true, &want{name: wname, profile: np, headless: headless})
		} else {
			target, w, aerr = r.resolve(ctx, c, label, ref, true, nil)
		}
	default:
		// The secret tool, events, record and human follow their session too, and make none.
		target, w, aerr = r.resolve(ctx, c, label, ref, createsImplicitly[tool], nil)
	}
	if aerr != nil {
		return tools.ErrorResult(aerr)
	}
	if w != nil {
		node, release, perr := r.place(c, *w)
		if perr != nil {
			return tools.ErrorResult(perr)
		}
		defer release()
		if node == "" {
			return nil
		}
		target = node
	}
	if target == "" {
		return nil
	}
	return r.forward(ctx, c, target, tool, call.Args)
}

// resolve finds where a call naming ref (or none) runs: a node ("" for the front), or a
// placement when the call would create the session. creates says the call makes the session
// when it does not exist (driving tools do, for default names and unnamed calls).
func (r *Router) resolve(ctx context.Context, c session.Caller, label, ref string, creates bool, w *want) (string, *want, *action.Error) {
	if ref == "" {
		r.mu.Lock()
		cs := r.callerLocked(c)
		cur, has, curName := cs.curNode, cs.hasCur, cs.curName
		var stale bool
		if has && cur != "" {
			e := r.lookupLocked(label, curName)
			stale = e == nil || e.node != cur
		}
		var dflt string
		if !has || stale {
			// The node that runs one of the tenant's default sessions applies the usual rule
			// for unnamed calls (its own "default", or the next free "default-N").
			for _, e := range r.table[label] {
				if session.IsDefaultName(e.name) {
					if ns := r.nodes[e.node]; ns != nil && ns.state == StateUp {
						dflt = e.node
						break
					}
				}
			}
		}
		r.mu.Unlock()
		switch {
		case has && !stale:
			if cur == "" {
				return "", nil, nil
			}
			return cur, nil, r.reachable(cur)
		case !creates:
			if has && stale {
				return "", nil, action.New(session.CodeNotFound, "this caller's current session is gone",
					`Name one with session=…, or list them with session(action="list").`)
			}
			return "", nil, nil
		case dflt != "":
			return dflt, nil, nil
		}
		if w == nil {
			w = &want{}
		}
		return "", w, nil
	}
	r.mu.Lock()
	e := r.lookupLocked(label, ref)
	r.mu.Unlock()
	if e == nil && !(r.o.Local && r.o.LocalFind(c, ref)) && !session.IsDefaultName(ref) && w == nil {
		r.resync(ctx)
		r.mu.Lock()
		e = r.lookupLocked(label, ref)
		r.mu.Unlock()
	}
	if e != nil {
		return e.node, nil, r.reachable(e.node)
	}
	if r.o.Local && r.o.LocalFind(c, ref) {
		return "", nil, nil
	}
	if creates && (w != nil || session.IsDefaultName(ref)) {
		if w == nil {
			w = &want{name: ref}
		}
		return "", w, nil
	}
	if r.o.Local {
		return "", nil, nil // the front answers: not found
	}
	r.mu.Lock()
	t, ok := r.tombs[refKey(label, ref)]
	r.mu.Unlock()
	if ok && time.Since(t.at) < tombTTL {
		return "", nil, action.New(session.CodeNotFound, fmt.Sprintf("session %q is gone: %s", ref, t.why),
			`Create a new one; list yours with session(action="list").`)
	}
	return "", nil, action.New(session.CodeNotFound, fmt.Sprintf("there is no session %q", ref),
		`List your sessions with session(action="list").`)
}

// reachable refuses a call to a node that is down: its session is unreachable, not gone.
func (r *Router) reachable(node string) *action.Error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ns := r.nodes[node]
	switch {
	case ns == nil:
		return action.New(session.CodeNotFound, "the node of this session was removed from the front", "Create a new session.")
	case ns.state == StateDown || ns.state == StateBroken:
		return action.New(CodeNodeUnreachable, fmt.Sprintf("node %s, which runs this session, does not answer", node),
			"Retry later: the session is kept on its node and is not recreated elsewhere.")
	}
	return nil
}

// reserveLocked holds a placement in flight: a name the caller is creating (or one unnamed
// create), a share of the node and of the key. r.mu is held.
func (r *Router) reserveLocked(label, node, name string) func() {
	r.pending[node]++
	k := refKey(label, name)
	r.reserved[k]++
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.pending[node]--; r.pending[node] <= 0 {
				delete(r.pending, node)
			}
			if r.reserved[k]--; r.reserved[k] <= 0 {
				delete(r.reserved, k)
			}
			r.mu.Unlock()
		})
	}
}

// Observe records a call the front ran itself: the caller's current session is then the
// front's.
func (r *Router) Observe(c session.Caller, res *tools.Result) {
	if res == nil || res.Session == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cs := r.callerLocked(c)
	cs.curNode, cs.curName, cs.hasCur = "", res.Session, true
}

func normProfile(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", nil
	}
	return profile.NormalizeName(p)
}

// forward runs a call on a node as the caller's node-side client and returns the node's result
// as it is. Only failures of the front's own requests are put in its words: an unreachable node
// (NODE_UNREACHABLE), a node that refuses the front's key.
func (r *Router) forward(ctx context.Context, c session.Caller, node, tool string, args json.RawMessage) *tools.Result {
	r.mu.Lock()
	ns := r.nodes[node]
	r.mu.Unlock()
	if ns == nil || ns.cl == nil {
		return tools.ErrorResult(action.New(CodeNodeUnreachable, "node "+node+" is not configured on the front any more", "Create a new session."))
	}
	label := labelOf(c)
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.o.CallLimit)
		defer cancel()
	}
	start := time.Now()
	res, cid, err := r.callOnce(ctx, c, ns, label, tool, args, "")
	if err == nil && res.Error != nil && res.Error.Code == "CLIENT_UNKNOWN" {
		// The node ended the client (it restarted, or it was idle): start another, once. The
		// call never ran.
		res, _, err = r.callOnce(ctx, c, ns, label, tool, args, cid)
	}
	d := time.Since(start)
	switch {
	case err != nil && ctx.Err() != nil:
		r.met.calls.Inc(node, "cancelled")
		return tools.ErrorResult(action.New(tools.CodeCancelled, "the call was cancelled", ""))
	case err != nil:
		r.met.calls.Inc(node, "unreachable")
		r.met.errors.Inc(node, "unreachable")
		ns.checkSoon()
		r.log.Warn("a call to a node failed", "node", node, "tool", tool, "err", err)
		msg := fmt.Sprintf("node %s, which runs this session, did not answer", node)
		if errors.Is(err, errTooLarge) {
			return tools.ErrorResult(action.New(tools.CodeResultTooLarge, "the result is larger than the front relays", "Ask for less (a smaller screenshot, fewer tokens)."))
		}
		if errors.Is(err, errFrontBusy) {
			return tools.ErrorResult(action.New(tools.CodeServiceUnavailable, "the front is relaying as much as it may at once", "Retry in a moment."))
		}
		return tools.ErrorResult(action.Wrap(err, CodeNodeUnreachable, msg, "Retry later: the session is kept on its node and is not recreated elsewhere."))
	case res.Error != nil && refusedCodes[res.Error.Code]:
		r.met.calls.Inc(node, "refused")
		r.met.errors.Inc(node, "refused")
		r.log.Error("a node refused the front's request", "node", node, "code", string(res.Error.Code))
		return tools.ErrorResult(action.New(CodeNodeUnreachable, fmt.Sprintf("node %s refused the front's request", node),
			"Ask the operator to check the node's key (reya-browser node test)."))
	case res.IsError():
		r.met.calls.Inc(node, "error")
	default:
		r.met.calls.Inc(node, "ok")
	}
	r.met.duration.Observe(d.Seconds(), node)
	if res.Session != "" {
		id := ""
		if tool == "session" {
			var info struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if raw, ok := res.Data.(json.RawMessage); ok && json.Unmarshal(raw, &info) == nil && strings.EqualFold(info.Name, res.Session) {
				id = info.ID
			}
		}
		r.mu.Lock()
		closed := tool == "session" && res.OK && isCloseArgs(args)
		if closed {
			if e := r.lookupLocked(label, res.Session); e != nil && e.node == node {
				delete(r.table[label], e.id)
				r.tombLocked(label, e, "it was closed")
			}
		} else {
			r.learnLocked(label, node, res.Session, id)
			cs := r.callerLocked(c)
			cs.curNode, cs.curName, cs.hasCur = node, res.Session, true
		}
		r.mu.Unlock()
	}
	return res
}

func isCloseArgs(args json.RawMessage) bool {
	var a struct {
		Action string `json:"action"`
	}
	return json.Unmarshal(args, &a) == nil && a.Action == "close"
}

func (r *Router) callOnce(ctx context.Context, c session.Caller, ns *nodeState, label, tool string, args json.RawMessage, stale string) (*tools.Result, string, error) {
	cid, err := r.clientFor(ctx, c, ns, stale)
	if err != nil {
		var ne *nodeError
		if errors.As(err, &ne) {
			return tools.ErrorResult(ne.e), "", nil
		}
		return nil, "", err
	}
	res, err := ns.cl.call(ctx, label, cid, tool, args)
	return res, cid, err
}

// routeProfile runs the profile tool where the profile lives: on the node it is pinned to or
// found on, else on the front. A new profile is made where a session with it would be placed.
func (r *Router) routeProfile(ctx context.Context, c session.Caller, call *tools.Call, act, name string) *tools.Result {
	if act == "list" || name == "" {
		return nil // lists merge on the front; anything else without a name is the front's (Route refuses it without cluster.local)
	}
	n, err := profile.NormalizeName(name)
	if err != nil {
		return nil
	}
	r.mu.Lock()
	var holders []string
	for nn, ns := range r.nodes {
		if slices.Contains(ns.cfg.Profiles, n) || slices.Contains(ns.info.Profiles, n) {
			holders = append(holders, nn)
		}
	}
	r.mu.Unlock()
	sort.Strings(holders)
	switch {
	case len(holders) > 0:
		if aerr := r.reachable(holders[0]); aerr != nil {
			return tools.ErrorResult(aerr)
		}
		return r.forward(ctx, c, holders[0], "profile", call.Args)
	case r.o.Local && r.o.LocalProfile(n):
		return nil
	case act == "create":
		node, release, perr := r.place(c, want{profile: n})
		if perr != nil {
			return tools.ErrorResult(perr)
		}
		defer release()
		if node == "" {
			return nil
		}
		res := r.forward(ctx, c, node, "profile", call.Args)
		if ns := r.node(node); ns != nil {
			ns.checkSoon()
		}
		return res
	case r.o.Local:
		return nil
	}
	return tools.ErrorResult(action.New(profile.CodeNotFound, fmt.Sprintf("no node has the profile %q", n),
		`List them with profile(action="list").`))
}

func (r *Router) node(name string) *nodeState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nodes[name]
}

// ---- ended keys ----

// EndTenant closes everything a label (a revoked, expired or removed API key of the front) has
// on the nodes: its node-side clients end, and every session of the label on every node is
// closed, retried while a node does not answer until done.
func (r *Router) EndTenant(label string) {
	if label == "" || label == LocalLabel || !ValidLabel(label) {
		return
	}
	r.mu.Lock()
	for name := range r.nodes {
		r.endLocked(label, name)
	}
	for owner, cs := range r.callers {
		if cs.label != label {
			continue
		}
		delete(r.callers, owner)
		for node, rc := range cs.clients {
			if ns := r.nodes[node]; ns != nil && ns.cl != nil {
				go ns.cl.endClient(context.Background(), label, rc.id)
			}
		}
	}
	for id, e := range r.table[label] {
		r.tombLocked(label, e, "its API key ended")
		delete(r.table[label], id)
	}
	r.mu.Unlock()
}

// endLocked marks a label's sessions on a node to close.
func (r *Router) endLocked(label, node string) {
	m := r.ending[label]
	if m == nil {
		m = map[string]bool{}
		r.ending[label] = m
	}
	if !m[node] {
		m[node] = true
		select {
		case r.endWake <- struct{}{}:
		default:
		}
	}
}

// closer closes the sessions of ended labels, node by node, until none is left.
func (r *Router) closer() {
	defer r.wg.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		case <-r.endWake:
		}
		type job struct {
			label, node string
			cl          *nodeClient
		}
		var jobs []job
		r.mu.Lock()
		for label, nodes := range r.ending {
			for node := range nodes {
				ns := r.nodes[node]
				switch {
				case ns == nil:
					delete(nodes, node) // the node was removed: nothing to reach
				case ns.cl != nil && ns.state == StateUp:
					jobs = append(jobs, job{label, node, ns.cl})
				}
			}
			if len(nodes) == 0 {
				delete(r.ending, label)
			}
		}
		r.mu.Unlock()
		for _, j := range jobs {
			if err := r.closeLabel(r.ctx, j.cl, j.label); err != nil {
				r.log.Warn("the sessions of an ended API key could not all be closed on a node yet; retrying", "node", j.node, "label", j.label, "err", err)
				continue
			}
			r.mu.Lock()
			if m := r.ending[j.label]; m != nil {
				delete(m, j.node)
				if len(m) == 0 {
					delete(r.ending, j.label)
				}
			}
			r.mu.Unlock()
			r.log.Info("the sessions of an ended API key were closed on a node", "node", j.node, "label", j.label)
		}
	}
}

// closeLabel closes every session of a label on a node through a client of its own.
func (r *Router) closeLabel(ctx context.Context, cl *nodeClient, label string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id, _, err := cl.newClient(ctx, label, "front-ending")
	if err != nil {
		return err
	}
	defer cl.endClient(context.Background(), label, id)
	res, err := cl.call(ctx, label, id, "session", json.RawMessage(`{"action":"list"}`))
	if err != nil {
		return err
	}
	if res.Error != nil {
		return fmt.Errorf("the node refused the list: %s", Clean(string(res.Error.Code), 40))
	}
	var lr session.ListResult
	raw, _ := rrData(res)
	if err := json.Unmarshal(raw, &lr); err != nil {
		return errors.New("the node's list does not parse")
	}
	failed := 0
	for _, i := range lr.Sessions {
		if i.State == session.StateClosed {
			continue
		}
		b, _ := json.Marshal(map[string]string{"action": "close", "name": i.ID})
		cr, err := cl.call(ctx, label, id, "session", b)
		if err != nil || (cr.Error != nil && cr.Error.Code != session.CodeNotFound) {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d session(s) did not close", failed)
	}
	return nil
}
