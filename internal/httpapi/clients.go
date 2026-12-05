package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// disconnectTimeout bounds closing what an ended client leaves behind.
const disconnectTimeout = 30 * time.Second

// apiClient is one agent speaking through the API. Its calls share one lease owner and one
// connection handle, as an MCP connection's do, so leases hold across requests and end when the
// client ends or expires.
type apiClient struct {
	id     string
	caller session.Caller
	conn   *session.Conn
	// keyID is the API key that started the client ("" for the agent token). Only requests
	// signed in with that same key may use the client; its sessions are that key's own.
	keyID string
	// tenant is the session tenant of the credential that started the client: a front key's
	// client serves the one tenant label it was started for.
	tenant string
	// ctx is cancelled when the client ends: its running calls and streams stop.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	last    time.Time
	active  int
	gone    bool
	drained chan struct{} // closed once gone and no request runs
}

// clientTable holds the clients by id and expires idle ones.
type clientTable struct {
	idle  time.Duration
	max   int
	onEnd func(*apiClient)
	now   func() time.Time

	mu   sync.Mutex
	byID map[string]*apiClient
	n    uint64
	stop chan struct{}
	done bool
	// pending counts the clean-ups of ended clients still running, so closeAll can wait for
	// them: a service must not stop while an expired client's sessions are being closed.
	pending sync.WaitGroup
}

func newClientTable(idle time.Duration, maxClients int, onEnd func(*apiClient)) *clientTable {
	t := &clientTable{idle: idle, max: maxClients, onEnd: onEnd, now: time.Now, byID: map[string]*apiClient{},
		stop: make(chan struct{})}
	go t.reap()
	return t
}

// reap expires idle clients until the table is closed.
func (t *clientTable) reap() {
	tick := min(max(t.idle/4, 10*time.Millisecond), 30*time.Second)
	tk := time.NewTicker(tick)
	defer tk.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tk.C:
			t.sweep()
		}
	}
}

// sweep ends every client without a running request whose last request is older than idle.
func (t *clientTable) sweep() {
	now := t.now()
	var expired []*apiClient
	t.mu.Lock()
	for id, c := range t.byID {
		c.mu.Lock()
		if c.active == 0 && now.Sub(c.last) > t.idle {
			c.gone = true
			close(c.drained)
			expired = append(expired, c)
			delete(t.byID, id)
			t.pending.Add(1)
		}
		c.mu.Unlock()
	}
	t.mu.Unlock()
	for _, c := range expired {
		go func() {
			defer t.pending.Done()
			t.finish(c)
		}()
	}
}

// count is the number of known clients.
func (t *clientTable) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.byID)
}

// create registers a client named by the agent (for the owner id), started by p. At a limit it
// returns nil and why: the service's, or for an API key its own share or the share of all keys
// (keys together leave room for this machine's callers).
func (t *clientTable) create(name string, p principal) (*apiClient, string) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return nil, "the service is stopping"
	}
	why := t.fullLocked(p)
	if why != "" {
		t.mu.Unlock()
		t.sweep()
		t.mu.Lock()
		if why = t.fullLocked(p); why == "" && t.done {
			why = "the service is stopping"
		}
		if why != "" {
			t.mu.Unlock()
			return nil, why
		}
	}
	t.n++
	n := t.n
	ctx, cancel := context.WithCancel(context.Background())
	conn := session.NewConn()
	c := &apiClient{id: "c_" + hex.EncodeToString(b[:]), conn: conn, ctx: ctx, cancel: cancel, last: t.now(),
		drained: make(chan struct{}), keyID: p.keyID(), tenant: p.tenant()}
	c.caller = session.Caller{Owner: ownerID(name, n), Conn: conn}
	if p.kind == credKey {
		// The key's id is part of the owner id, so the action log and lease messages name it.
		c.caller.Owner = "api:" + p.key.ID + ":" + strings.TrimPrefix(ownerID(name, n), "api:")
		c.caller.Tenant, c.caller.Limits = p.tenant(), limitsOf(p.key)
	}
	t.byID[c.id] = c
	t.mu.Unlock()
	return c, ""
}

// fullLocked says why p may not have another client now, or "". t.mu is held.
func (t *clientTable) fullLocked(p principal) string {
	if len(t.byID) >= t.max {
		return "too many clients are connected"
	}
	if p.kind != credKey {
		return ""
	}
	per := p.key.Restrict.MaxClients
	if per <= 0 {
		per = keyShare(t.max)
	}
	keysCap := t.max - localReserve(t.max)
	mine, keyed, label, frontOthers := 0, 0, 0, 0
	tenant := p.tenant()
	for _, c := range t.byID {
		if c.keyID != "" {
			keyed++
			if c.keyID == p.key.ID {
				mine++
				if c.tenant == tenant {
					label++
				}
				if c.tenant != cluster.NodeTenant(p.key.ID, cluster.LocalLabel) {
					frontOthers++
				}
			}
		}
	}
	if p.key.Restrict.Front {
		// A front key's share bounds each of its tenants on its own, so one tenant cannot take
		// what the others need; together they leave a reserve to the front's own machine.
		switch {
		case label >= per:
			return "this tenant of the front has as many clients as it may"
		case keyed >= keysCap:
			return "API keys have as many clients as they may"
		case p.label != cluster.LocalLabel && frontOthers >= keysCap-frontLocalReserve(per):
			return "the front's tenants have as many clients as they may"
		}
		return ""
	}
	switch {
	case mine >= per:
		return "this API key has as many clients as it may"
	case keyed >= keysCap:
		return "API keys have as many clients as they may"
	}
	return ""
}

// callerFor is the client's caller for a request signed in as p: an API key's current limits
// apply, not those it had when the client started.
func (c *apiClient) callerFor(p principal) session.Caller {
	cl := c.caller
	if p.kind == credKey && p.key.ID == c.keyID {
		cl.Limits = limitsOf(p.key)
	}
	return cl
}

// ownerID is the lease owner id of a client: "api:<name>:<pid>:<n>", like the MCP server's. A
// client of an API key is "api:<key id>:<name>:<pid>:<n>".
func ownerID(name string, n uint64) string {
	name = strings.Map(func(r rune) rune {
		if r == ':' || r < 0x20 || r == 0x7f {
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	if len(name) > 64 {
		name = name[:64]
	}
	if name == "" {
		name = "client"
	}
	return "api:" + name + ":" + strconv.Itoa(os.Getpid()) + ":" + strconv.FormatUint(n, 10)
}

// acquireFor is acquire for a request signed in as p: a client another credential started is
// unknown to it.
func (t *clientTable) acquireFor(id string, p principal) *apiClient {
	c := t.acquire(id)
	if c != nil && (c.keyID != p.keyID() || c.tenant != p.tenant()) {
		t.release(c)
		return nil
	}
	return c
}

// endFor is end for a request signed in as p.
func (t *clientTable) endFor(id string, p principal) bool {
	t.mu.Lock()
	c := t.byID[id]
	t.mu.Unlock()
	if c == nil || c.keyID != p.keyID() || c.tenant != p.tenant() {
		return false
	}
	return t.end(id)
}

// keyIDs are the API keys that have clients.
func (t *clientTable) keyIDs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, c := range t.byID {
		if c.keyID != "" && !seen[c.keyID] {
			seen[c.keyID] = true
			out = append(out, c.keyID)
		}
	}
	return out
}

// ofKey are the ids of the clients an API key started.
func (t *clientTable) ofKey(keyID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for id, c := range t.byID {
		if c.keyID == keyID {
			out = append(out, id)
		}
	}
	return out
}

// acquire marks a request of the client as running. It fails for unknown and ended clients.
func (t *clientTable) acquire(id string) *apiClient {
	t.mu.Lock()
	c := t.byID[id]
	t.mu.Unlock()
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return nil
	}
	c.active++
	c.last = t.now()
	return c
}

// release marks a request of the client as done.
func (t *clientTable) release(c *apiClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
	c.last = t.now()
	if c.gone && c.active == 0 {
		close(c.drained)
	}
}

// end removes a client at its own request: its running requests are cancelled, and what it
// leaves behind is closed before end returns. It reports whether the client was known.
func (t *clientTable) end(id string) bool {
	t.mu.Lock()
	c := t.byID[id]
	delete(t.byID, id)
	if c != nil {
		t.pending.Add(1)
	}
	t.mu.Unlock()
	if c == nil {
		return false
	}
	defer t.pending.Done()
	c.mu.Lock()
	already := c.gone
	c.gone = true
	if !already && c.active == 0 {
		close(c.drained)
	}
	c.mu.Unlock()
	if already {
		return false
	}
	c.cancel()
	t.finish(c)
	return true
}

// finish waits for the client's requests to return, then lets the server close what it leaves.
func (t *clientTable) finish(c *apiClient) {
	c.cancel()
	select {
	case <-c.drained:
	case <-time.After(disconnectTimeout):
	}
	t.onEnd(c)
}

// closeAll ends the table: requests of every client are cancelled and their connection handles
// closed. What they leave behind is the service's to close. Clean-ups of clients that ended or
// expired before are waited for, up to a bound.
func (t *clientTable) closeAll() {
	t.mu.Lock()
	if !t.done {
		t.done = true
		close(t.stop)
	}
	all := make([]*apiClient, 0, len(t.byID))
	for id, c := range t.byID {
		all = append(all, c)
		delete(t.byID, id)
	}
	t.mu.Unlock()
	for _, c := range all {
		c.mu.Lock()
		if !c.gone {
			c.gone = true
			if c.active == 0 {
				close(c.drained)
			}
		}
		c.mu.Unlock()
		c.cancel()
		c.conn.Close()
	}
	// No clean-up starts once done is set (sweep and end add to pending under t.mu, and the
	// table is empty), so waiting cannot race a late Add.
	waited := make(chan struct{})
	go func() {
		t.pending.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(cleanupWait):
	}
}

// cleanupWait bounds how long closing the table waits for clean-ups: each waits for its
// client's requests, then for its sessions to close, each step bounded by disconnectTimeout.
const cleanupWait = 2*disconnectTimeout + 5*time.Second

// endClient closes what an ended client leaves behind, as the MCP server does when a
// connection closes: first the disconnect hook (its sessions), then its connection handle,
// which ends any lease it still holds.
func (s *Server) endClient(c *apiClient) {
	if s.o.OnDisconnect != nil {
		ctx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		s.o.OnDisconnect(ctx, c.caller)
		cancel()
	}
	c.conn.Close()
	s.log.Debug("api client ended", "owner", c.caller.Owner)
}

// withClient runs h for the client named by the client header, counting the request as the
// client's activity.
func (s *Server) withClient(h func(w http.ResponseWriter, r *http.Request, c *apiClient)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get(ClientHeader))
		if id == "" {
			s.write(w, r, fail(CodeClientRequired, "this route needs a client id",
				"POST /v1/clients once, then send its client id in the "+ClientHeader+" header on every request."))
			return
		}
		c := s.clients.acquireFor(id, principalOf(r))
		if c == nil {
			s.write(w, r, fail(CodeClientUnknown, "this client id is unknown or has expired",
				"POST /v1/clients again; sessions the old client held were closed."))
			return
		}
		defer s.clients.release(c)
		h(w, r, c)
	}
}
