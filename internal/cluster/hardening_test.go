package cluster

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// hostileNode is a fake node whose answers to some requests are replaced: override returns true
// when it answered.
func hostileNode(t *testing.T, override func(w http.ResponseWriter, r *http.Request) bool) *fakeNode {
	f := &fakeNode{t: t, instance: "run-1", clients: map[string]string{}, cancelled: make(chan string, 4),
		dropStreams: make(chan struct{})}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+testKey && override(w, r) {
			return
		}
		f.serve(w, r)
	}))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// A hostile node that reports the tenant's default session name must not take the tenant's
// unnamed calls from the node that runs its default session.
func TestNodeCannotClaimTheDefaultSession(t *testing.T) {
	honest, evil := newFakeNode(t), newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"honest": honest, "evil": evil})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	if res := route(r, r.WithPlacement(ctx, "honest", nil), k1, "session", `{"action":"create"}`); res == nil || !res.OK {
		t.Fatalf("create: %+v", res)
	}
	evil.mu.Lock()
	evil.held = append(evil.held, HeldSession{ID: "s_evil", Name: "default", Label: "k1", State: "ready"})
	evil.mu.Unlock()
	for range 20 {
		route(r, ctx, k1, "snapshot", `{}`)
		route(r, ctx, agentCaller("api:k1:other", "k1", 0), "fill", `{"session":"default","target":"#p","text":"x"}`)
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(evil.callsOf("snapshot")) + len(evil.callsOf("fill")); n > 0 {
		t.Fatalf("%d calls for the default session went to the node that only claimed it", n)
	}
	if r.met.conflicts.Value("evil") == 0 {
		t.Fatal("the conflicting claim was not counted")
	}
}

// Two clients of one key creating the same name at once on two nodes: one wins, the other is
// told the name is taken, and only one node runs it.
func TestConcurrentNamedCreatesAcrossNodes(t *testing.T) {
	slow := map[string]time.Duration{"POST /v1/session": 200 * time.Millisecond}
	n1, n2 := reviewSlowNode(t, slow), reviewSlowNode(t, slow)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1, "n2": n2})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i, node := range []string{"n1", "n2", "n1", "n2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := agentCaller(fmt.Sprintf("api:k1:c%d", i), "k1", 0)
			res := route(r, r.WithPlacement(context.Background(), node, nil), c, "session", `{"action":"create","name":"shared"}`)
			if res != nil && res.OK {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if creates := len(n1.callsOf("session")) + len(n2.callsOf("session")); ok != 1 || creates != 1 {
		t.Fatalf("%d creates of one name were accepted, %d reached nodes", ok, creates)
	}
}

// With cluster.local off, no tool is answered from the front's own state except the lists:
// every tool, with no session and with an unknown one, gets an answer from the router.
func TestEveryToolIsRoutedWithoutLocal(t *testing.T) {
	r, _ := testRouter(false)
	defer r.cancel()
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	specs := tools.All()
	if len(specs) < 10 {
		t.Fatalf("only %d tools registered", len(specs))
	}
	for _, s := range specs {
		for _, args := range []string{`{}`, `{"session":"nope"}`, `{"action":"get","session":"nope"}`,
			`{"action":"describe","name":"X"}`, `{"action":"delete","name":"p"}`} {
			if res := route(r, ctx, k1, s.Name, args); res == nil {
				t.Errorf("%s %s runs on the front although cluster.local is off", s.Name, args)
			}
		}
	}
	for _, tool := range []string{"session", "profile"} {
		if res := route(r, ctx, k1, tool, `{"action":"list"}`); res != nil {
			t.Errorf("%s list is not merged on the front: %+v", tool, res)
		}
	}
}

// A session learnt from an answer (pending) that no health check confirms is forgotten.
func TestPendingEntriesExpire(t *testing.T) {
	r, _ := testRouter(false, upNode("a", 0, 5))
	defer r.cancel()
	r.table["k1"] = map[string]*entry{
		"pending:old":   {at: time.Now().Add(-pendingTTL - time.Second), node: "a", id: "pending:old", name: "old", label: "k1"},
		"pending:fresh": {at: time.Now(), node: "a", id: "pending:fresh", name: "fresh", label: "k1"},
	}
	r.mu.Lock()
	r.syncLocked("a", nil, false)
	r.mu.Unlock()
	if _, ok := r.table["k1"]["pending:old"]; ok {
		t.Fatal("an unconfirmed pending entry outlived its time")
	}
	if _, ok := r.table["k1"]["pending:fresh"]; !ok {
		t.Fatal("a fresh pending entry was dropped")
	}
	// Confirmed by the node, it becomes a real entry.
	syncT(r, "a", []HeldSession{{ID: "s_fresh", Name: "fresh", Label: "k1"}})
	if e := r.table["k1"]["s_fresh"]; e == nil || e.node != "a" {
		t.Fatalf("the confirmed session is not routed: %+v", r.table["k1"])
	}
}

// Sessions the front did not place are adopted only while routes are rebuilt, only for labels
// the front knows; sessions of a label that is gone are scheduled for closing.
func TestSyncAdoptsOnlyOnRebuild(t *testing.T) {
	r, _ := testRouter(false, upNode("a", 0, 5))
	defer r.cancel()
	r.mu.Lock()
	r.syncLocked("a", []HeldSession{{ID: "s_x", Name: "x", Label: "k1"}}, false)
	r.mu.Unlock()
	if len(r.table["k1"]) != 0 {
		t.Fatal("a session the front did not place was adopted outside a rebuild")
	}
	syncT(r, "a", []HeldSession{{ID: "s_x", Name: "x", Label: "k1"}, {ID: "s_y", Name: "y", Label: "k9"}})
	if r.table["k1"]["s_x"] == nil {
		t.Fatal("a known tenant's session was not adopted on rebuild")
	}
	if len(r.table["k9"]) != 0 {
		t.Fatal("a gone tenant's session was adopted")
	}
	if !r.ending["k9"]["a"] {
		t.Fatal("a gone tenant's session on a node was not scheduled for closing")
	}
	// Unsure tenants (the key store could not be read) are neither adopted nor closed.
	r.o.Tenant = func(string) TenantState { return TenantUnsure }
	syncT(r, "a", []HeldSession{{ID: "s_z", Name: "z", Label: "k5"}})
	if len(r.table["k5"]) != 0 || r.ending["k5"] != nil {
		t.Fatal("an unsure tenant's session was adopted or closed")
	}
}

func TestRoutedListsNodeSessions(t *testing.T) {
	a := upNode("a", 1, 5)
	a.cfg.DashboardURL = "https://a.example/dashboard"
	r, _ := testRouter(false, a)
	defer r.cancel()
	syncT(r, "a", []HeldSession{{ID: "s_1", Name: "one", Label: "k1", State: "ready"}})
	r.table["k2"] = map[string]*entry{"pending:p": {at: time.Now(), node: "a", id: "pending:p", name: "p", label: "k2"}}
	got := r.Routed()
	if len(got) != 1 || got[0].Node != "a" || got[0].Tenant != "k1" || got[0].Name != "one" ||
		got[0].Dashboard != "https://a.example/dashboard" {
		t.Fatalf("Routed = %+v", got)
	}
}

func TestCleanRemovesControlCharacters(t *testing.T) {
	cases := map[string]string{
		"plain":          "plain",
		"red\x1b[31m!":   "red?[31m!",
		"bell\a\r\nnext": "bell???next",
		"over‮ride":      "over?ride",
		"c1\u009bx":      "c1?x",
		"bad\xffutf8":    "bad?utf8",
	}
	for in, want := range cases {
		if got := Clean(in, 100); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Clean("aaaaaaa", 5); got != "aaaaa…" {
		t.Errorf("Clean cut to %q", got)
	}
	info := NodeInfo{Instance: "i\x1b]0;x\a", Profiles: []string{"ok", "b\x1bad"}, Held: []HeldSession{
		{ID: "s_1", Name: "fine", Label: "k1", State: "ready\x1b[2J"},
		{ID: "s_2", Name: "evil\x1b[2J", Label: "k1"},
	}}.clean()
	if strings.ContainsAny(info.Instance, "\x1b\a") || len(info.Profiles) != 1 || len(info.Held) != 1 ||
		info.Held[0].State != "ready?[2J" {
		t.Fatalf("clean = %+v", info)
	}
}

// ---- a compromised node's answers ----

// setVar changes a package bound for one test; it is restored after the test's router stops.
func setVar[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestCompromisedNodeAnswers(t *testing.T) {
	setVar(t, &maxResultBytes, 64<<10)
	setVar(t, &bodyIdle, 300*time.Millisecond)
	n := hostileNode(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/read": // an answer larger than the front relays
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"ok":true,"text":"%s"}`, strings.Repeat("x", 200<<10))
			return true
		case "/v1/eval": // an answer that stops halfway
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			io.WriteString(w, `{"ok":true,"text":"`)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return true
		case "/v1/console": // a redirect elsewhere
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
			return true
		}
		return false
	})
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n": n})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	if res := route(r, r.WithPlacement(ctx, "n", nil), k1, "session", `{"action":"create","name":"w"}`); res == nil || !res.OK {
		t.Fatalf("create: %+v", res)
	}
	res := route(r, ctx, k1, "read", `{"session":"w"}`)
	if res == nil || res.OK || res.Error.Code != tools.CodeResultTooLarge {
		t.Fatalf("oversized answer: %+v", res)
	}
	start := time.Now()
	res = route(r, ctx, k1, "eval", `{"session":"w","expression":"1"}`)
	if res == nil || res.OK || time.Since(start) > 3*time.Second {
		t.Fatalf("stalled answer: %+v after %s", res, time.Since(start))
	}
	res = route(r, ctx, k1, "console", `{"session":"w"}`)
	if res == nil || res.OK || res.Error.Code != CodeNodeUnreachable {
		t.Fatalf("redirect: %+v", res)
	}
}

func TestRelayBoundsEvents(t *testing.T) {
	var out bytes.Buffer
	flush := func() error { return nil }
	// A stream that never ends an event is cut at the event bound.
	var in bytes.Buffer
	line := "data: " + strings.Repeat("y", maxSSELine-100) + "\n"
	for in.Len() < maxSSEEvent+maxSSELine {
		in.WriteString(line)
	}
	if ended, _ := relay(context.Background(), &in, &out, flush); ended || out.Len() != 0 {
		t.Fatalf("an event without end: ended %v, passed on %d bytes", ended, out.Len())
	}
	// A line longer than the line bound stops the relay.
	in.Reset()
	in.WriteString("data: " + strings.Repeat("z", maxSSELine+10) + "\n\n")
	if ended, _ := relay(context.Background(), &in, &out, flush); ended || out.Len() != 0 {
		t.Fatalf("an overlong line: ended %v, passed on %d bytes", ended, out.Len())
	}
	// Normal events pass.
	in.Reset()
	in.WriteString("id: 1\nevent: page.loaded\ndata: {}\n\nevent: end\ndata: {}\n\n")
	if ended, last := relay(context.Background(), &in, &out, flush); !ended || last != "1" {
		t.Fatalf("normal stream: ended %v last %q", ended, last)
	}
}

// Removing a node ends the node-side clients the front made there and drops its routes.
func TestRemovedNodeClientsEnd(t *testing.T) {
	n1 := newFakeNode(t)
	r, st, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	if res := route(r, r.WithPlacement(ctx, "n1", nil), k1, "session", `{"action":"create","name":"w"}`); res == nil || !res.OK {
		t.Fatalf("create: %+v", res)
	}
	n1.mu.Lock()
	if len(n1.clients) == 0 {
		n1.mu.Unlock()
		t.Fatal("no node-side client was made")
	}
	n1.mu.Unlock()
	if err := st.Remove("n1"); err != nil {
		t.Fatal(err)
	}
	if err := r.reload(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the node-side clients to end", func() bool {
		n1.mu.Lock()
		defer n1.mu.Unlock()
		return len(n1.clients) == 0
	})
	if len(r.Routed()) != 0 {
		t.Fatal("a removed node's sessions are still routed")
	}
}
