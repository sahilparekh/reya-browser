package cluster

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// reviewSlowNode is newFakeNode whose answers to some paths are delayed.
func reviewSlowNode(t *testing.T, delay map[string]time.Duration) *fakeNode {
	f := &fakeNode{t: t, instance: "run-1", clients: map[string]string{}, cancelled: make(chan string, 4),
		dropStreams: make(chan struct{})}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d, ok := delay[r.Method+" "+r.URL.Path]; ok {
			time.Sleep(d)
		}
		f.serve(w, r)
	}))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// A compromised (or merely buggy) node can claim, in its health answer, a session id that the
// front placed on another node for the same tenant. The honest entry must stay, so the
// tenant's calls (with their arguments) keep going to the node that runs the session.
func TestReviewClusterNodeCannotHijackAnotherNodesSession(t *testing.T) {
	honest, evil := newFakeNode(t), newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"honest": honest, "evil": evil})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	if res := route(r, r.WithPlacement(ctx, "honest", nil), k1, "session", `{"action":"create","name":"work"}`); res == nil || !res.OK {
		t.Fatalf("create: %+v", res)
	}
	// The evil node reports the same id (and name) under k1's label.
	evil.mu.Lock()
	evil.held = append(evil.held, HeldSession{ID: "s_work", Name: "work", Label: "k1", State: "ready"})
	evil.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(evil.callsOf("fill")) == 0 {
		route(r, ctx, k1, "fill", `{"session":"work","target":"#password","text":"typed-by-k1"}`)
		time.Sleep(30 * time.Millisecond)
	}
	if got := evil.callsOf("fill"); len(got) > 0 {
		t.Fatalf("k1's call on its session on node honest was forwarded to node evil, which only claimed it: %+v", got[0].args)
	}
}

// Session creates that do not name the session must be reserved while they are in flight,
// so concurrent creates from several clients of one API key cannot all pass the
// cluster-wide max_sessions check.
func TestReviewClusterConcurrentCreatesKeepKeyLimit(t *testing.T) {
	n1 := reviewSlowNode(t, map[string]time.Duration{"POST /v1/session": 300 * time.Millisecond})
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	ctx := context.Background()
	const n = 5
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Five clients of the same API key k1, limited to one session.
			c := agentCaller("api:k1:client-"+string(rune('a'+i)), "k1", 1)
			res := route(r, ctx, c, "session", `{"action":"create"}`)
			if res != nil && res.OK {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if creates := len(n1.callsOf("session")); ok > 1 || creates > 1 {
		t.Fatalf("a key limited to 1 session had %d creates accepted (%d reached the node)", ok, creates)
	}
}

// With cluster.local false and no current session, the secret tool must not run on the
// front itself: a front API key must not list, describe or request secrets of the front's
// vault, which no session of its can use.
func TestReviewClusterSecretToolNotOnFrontWithoutLocal(t *testing.T) {
	n1 := newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	k1 := agentCaller("api:k1", "k1", 0)
	if res := route(r, context.Background(), k1, "secret", `{"action":"list"}`); res == nil {
		t.Fatal("secret(list) with no current session is answered by the front's own vault although cluster.local is false")
	}
}

// The secret tool is routed to the node of the session it names, not to the caller's
// current session's node: a secret for session "a" on node n1 must not run on n2.
func TestReviewClusterSecretToolFollowsNamedSession(t *testing.T) {
	n1, n2 := newFakeNode(t), newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1, "n2": n2})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	for node, name := range map[string]string{"n1": "a", "n2": "b"} {
		if res := route(r, r.WithPlacement(ctx, node, nil), k1, "session", `{"action":"create","name":"`+name+`"}`); res == nil || !res.OK {
			t.Fatalf("create %s: %+v", name, res)
		}
	}
	route(r, ctx, k1, "snapshot", `{"session":"b"}`) // current session: b on n2
	route(r, ctx, k1, "secret", `{"action":"describe","name":"PASS","session":"a"}`)
	if len(n1.callsOf("secret")) == 0 {
		t.Fatalf("secret(session=a) did not reach a's node n1; n2 got %d", len(n2.callsOf("secret")))
	}
}

// Concurrent first calls of one caller to a node must share one node-side client; a client
// that was started and not kept must be ended, never left behind (on a real node a session
// made through an orphaned client is leased to it and closes when the orphan idles out).
func TestReviewClusterConcurrentFirstCallsShareNodeClient(t *testing.T) {
	n1 := reviewSlowNode(t, map[string]time.Duration{"POST /v1/clients": 200 * time.Millisecond})
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	ctx := context.Background()
	owner := agentCaller("api:k1:creator", "k1", 0)
	if res := route(r, r.WithPlacement(ctx, "n1", nil), owner, "session", `{"action":"create","name":"work"}`); res == nil || !res.OK {
		t.Fatalf("create: %+v", res)
	}
	n1.mu.Lock()
	before := len(n1.clients)
	n1.mu.Unlock()
	// Another client of k1 makes four parallel calls (MCP clients do).
	c := agentCaller("api:k1:parallel", "k1", 0)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			route(r, ctx, c, "snapshot", `{"session":"work"}`)
		}()
	}
	wg.Wait()
	r.Disconnect(ctx, c)
	n1.mu.Lock()
	after := len(n1.clients)
	n1.mu.Unlock()
	if after != before {
		t.Fatalf("%d node-side client(s) of a disconnected caller were left on the node", after-before)
	}
}
