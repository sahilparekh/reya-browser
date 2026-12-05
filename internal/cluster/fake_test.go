package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// fakeNode answers the requests a front sends a node, over TLS with its own certificate, and
// records them.
type fakeNode struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// instance is the run of the service; held its sessions, by label.
	instance string
	held     []HeldSession
	clients  map[string]string // id → label
	nextID   int
	calls    []fakeCall
	// block makes wait calls hold until their request is cancelled, reported on cancelled.
	cancelled chan string
	// streams are closed (as a dropped connection) when dropStreams is closed.
	dropStreams chan struct{}
	unauth      bool
}

type fakeCall struct {
	tool, label, client string
	args                map[string]any
}

func newFakeNode(t *testing.T) *fakeNode {
	f := &fakeNode{t: t, instance: "run-1", clients: map[string]string{}, cancelled: make(chan string, 4),
		dropStreams: make(chan struct{})}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeNode) caPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
}

func writeEnv(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errEnv(code, msg, hint string) map[string]any {
	return map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg, "hint": hint}}
}

func (f *fakeNode) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	unauth := f.unauth
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testKey || unauth {
		writeEnv(w, 401, errEnv("UNAUTHORIZED", "bad credentials", ""))
		return
	}
	label := r.Header.Get(TenantHeader)
	if !ValidLabel(label) {
		writeEnv(w, 403, errEnv(string(CodeTenantNotAllowed), "bad tenant", ""))
		return
	}
	path := r.URL.Path
	switch {
	case r.Method == "GET" && path == "/v1/auth":
		f.mu.Lock()
		info := NodeInfo{Instance: f.instance, Version: "fake", Limit: 10, HeadlessDefault: true, Profiles: []string{}, Held: append([]HeldSession{}, f.held...)}
		info.Sessions = len(info.Held)
		f.mu.Unlock()
		writeEnv(w, 200, map[string]any{"ok": true, "data": map[string]any{"credential": "key",
			"key": map[string]any{"restrict": map[string]any{"front": true}}, "node": info}})
	case r.Method == "POST" && path == "/v1/clients":
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("c%d", f.nextID)
		f.clients[id] = label
		f.mu.Unlock()
		writeEnv(w, 200, map[string]any{"ok": true, "data": map[string]any{"client": id, "idle_timeout_s": 60}})
	case r.Method == "DELETE" && strings.HasPrefix(path, "/v1/clients/"):
		f.mu.Lock()
		delete(f.clients, strings.TrimPrefix(path, "/v1/clients/"))
		f.mu.Unlock()
		writeEnv(w, 200, map[string]any{"ok": true})
	case r.Method == "POST" && strings.HasPrefix(path, "/v1/clients/"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/clients/"), "/ping")
		f.mu.Lock()
		_, ok := f.clients[id]
		f.mu.Unlock()
		if !ok {
			writeEnv(w, 404, errEnv("CLIENT_UNKNOWN", "no such client", ""))
			return
		}
		writeEnv(w, 200, map[string]any{"ok": true})
	case r.Method == "GET" && strings.HasSuffix(path, "/events"):
		if !f.knownClient(w, r, label) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		next := 1
		if v := r.Header.Get("Last-Event-ID"); v != "" {
			fmt.Sscanf(v, "%d", &next)
			next++
		}
		fmt.Fprintf(w, "id: %d\nevent: page.loaded\ndata: {\"n\":%d}\n\n", next, next)
		w.(http.Flusher).Flush()
		f.mu.Lock()
		drop := f.dropStreams
		f.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-drop:
			panic(http.ErrAbortHandler)
		}
	case r.Method == "POST" && strings.HasPrefix(path, "/v1/"):
		if !f.knownClient(w, r, label) {
			return
		}
		tool := strings.TrimPrefix(path, "/v1/")
		var args map[string]any
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		_ = json.Unmarshal(buf.Bytes(), &args)
		f.mu.Lock()
		f.calls = append(f.calls, fakeCall{tool: tool, label: label, client: r.Header.Get("X-Reya-Client"), args: args})
		f.mu.Unlock()
		f.tool(w, r, label, tool, args)
	default:
		writeEnv(w, 404, errEnv("ROUTE_NOT_FOUND", "no route", ""))
	}
}

func (f *fakeNode) knownClient(w http.ResponseWriter, r *http.Request, label string) bool {
	f.mu.Lock()
	l, ok := f.clients[r.Header.Get("X-Reya-Client")]
	f.mu.Unlock()
	if !ok || l != label {
		writeEnv(w, 404, errEnv("CLIENT_UNKNOWN", "no such client", ""))
		return false
	}
	return true
}

func (f *fakeNode) tool(w http.ResponseWriter, r *http.Request, label, tool string, args map[string]any) {
	name, _ := args["session"].(string)
	if tool == "session" {
		name, _ = args["name"].(string)
		if args["action"] == "list" {
			f.mu.Lock()
			infos := []map[string]any{}
			for _, h := range f.held {
				if h.Label == label {
					infos = append(infos, map[string]any{"id": h.ID, "name": h.Name, "state": "ready"})
				}
			}
			f.mu.Unlock()
			writeEnv(w, 200, map[string]any{"ok": true, "data": map[string]any{"sessions": infos, "limit": 10}})
			return
		}
		if args["action"] == "create" {
			if name == "" {
				name = "default"
			}
			f.mu.Lock()
			h := HeldSession{ID: "s_" + name, Name: name, Label: label, State: "ready"}
			f.held = append(f.held, h)
			f.mu.Unlock()
			writeEnv(w, 200, map[string]any{"ok": true, "session": name, "data": map[string]any{"id": h.ID, "name": name}})
			return
		}
	}
	if tool == "wait" {
		select {
		case <-r.Context().Done():
			f.cancelled <- name
		case <-time.After(20 * time.Second):
		}
		return
	}
	f.mu.Lock()
	var found *HeldSession
	for i := range f.held {
		h := &f.held[i]
		if h.Label == label && (name == "" || h.Name == name || h.ID == name) {
			found = h
		}
	}
	f.mu.Unlock()
	if found == nil {
		writeEnv(w, 404, errEnv("SESSION_NOT_FOUND", "no session", "list them"))
		return
	}
	if tool == "click" {
		writeEnv(w, 404, errEnv("ELEMENT_NOT_FOUND", `no element matches "#nope"`, "Take a snapshot and use a ref."))
		return
	}
	writeEnv(w, 200, map[string]any{"ok": true, "session": found.Name, "url": "https://app.test/", "text": "page of " + found.Name + " for " + label})
}

func (f *fakeNode) callsOf(tool string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.tool == tool {
			out = append(out, c)
		}
	}
	return out
}

func fakeFront(t *testing.T, local bool, nodes map[string]*fakeNode) (*Router, *Store, *pubLog) {
	t.Helper()
	st := OpenStore(privDir(t))
	for name, n := range nodes {
		if _, err := st.Add(Node{Name: name, URL: n.srv.URL}, testKey, n.caPEM()); err != nil {
			t.Fatal(err)
		}
	}
	return fakeRouterOn(t, st, local)
}

func fakeRouterOn(t *testing.T, st *Store, local bool) (*Router, *Store, *pubLog) {
	t.Helper()
	pl := &pubLog{}
	r, err := New(Options{Store: st, Local: local, HealthInterval: 100 * time.Millisecond, LocalMax: 4, Publish: pl.publish,
		Tenant: knownTenants("k1", "k2")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(context.Background()) })
	waitFor(t, "nodes up", func() bool {
		for _, s := range r.Status() {
			if s.State != StateUp {
				return false
			}
		}
		return true
	})
	return r, st, pl
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func route(r *Router, ctx context.Context, c session.Caller, tool, args string) *tools.Result {
	return r.Route(ctx, c, tool, &tools.Call{Args: json.RawMessage(args)})
}

func TestRoutingToNodes(t *testing.T) {
	n1, n2 := newFakeNode(t), newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1, "n2": n2})
	k1, k2 := agentCaller("api:k1", "k1", 0), agentCaller("api:k2", "k2", 0)
	ctx := context.Background()

	res := route(r, r.WithPlacement(ctx, "n2", nil), k1, "session", `{"action":"create","name":"work"}`)
	if res == nil || !res.OK || res.Session != "work" {
		t.Fatalf("create: %+v", res)
	}
	if len(n2.callsOf("session")) != 1 || n2.callsOf("session")[0].label != "k1" {
		t.Fatalf("the create did not reach n2 as k1: %+v", n2.callsOf("session"))
	}
	// Named, unnamed (the current session) and typed errors, all on n2, as k1.
	if res := route(r, ctx, k1, "snapshot", `{"session":"work"}`); res == nil || !res.OK || !strings.Contains(res.Text, "page of work for k1") {
		t.Fatalf("named: %+v", res)
	}
	if res := route(r, ctx, k1, "read", `{}`); res == nil || !res.OK || res.Session != "work" {
		t.Fatalf("unnamed: %+v", res)
	}
	res = route(r, ctx, k1, "click", `{"session":"work","target":"#nope"}`)
	if res == nil || res.Error == nil || res.Error.Code != "ELEMENT_NOT_FOUND" || res.Error.Hint != "Take a snapshot and use a ref." ||
		res.Error.Message != `no element matches "#nope"` {
		t.Fatalf("a typed error is not returned unchanged: %+v", res)
	}
	if len(n1.callsOf("snapshot")) != 0 {
		t.Fatal("a call reached the other node")
	}
	// Another tenant: the same name is another session, and k1's is unknown to it.
	if res := route(r, ctx, k2, "snapshot", `{"session":"s_work"}`); res == nil || res.Error == nil || res.Error.Code != session.CodeNotFound {
		t.Fatalf("k2 reaches k1's session by id: %+v", res)
	}
	for _, c := range append(n2.callsOf("snapshot"), n2.callsOf("read")...) {
		if c.label != "k1" {
			t.Fatalf("a call ran as %q", c.label)
		}
	}
	// One node-side client per caller and node.
	clients := map[string]bool{}
	for _, c := range n2.calls {
		clients[c.client] = true
	}
	if len(clients) != 1 {
		t.Fatalf("clients used: %v", clients)
	}
	// The node forgets the client (it restarted its API, or the client idled out): a new one is
	// made and the call runs once.
	n2.mu.Lock()
	n2.clients = map[string]string{}
	before := len(n2.calls)
	n2.mu.Unlock()
	if res := route(r, ctx, k1, "snapshot", `{"session":"work"}`); res == nil || !res.OK {
		t.Fatalf("after the node forgot the client: %+v", res)
	}
	if got := len(n2.callsOf("snapshot")); got != 2 || len(n2.calls) != before+1 {
		t.Fatalf("the call did not run exactly once more: %d snapshots", got)
	}
	// Lists fan out with the node named.
	list, down, _ := r.Sessions(ctx, k1)
	if len(down) != 0 || len(list) != 1 || list[0].Node != "n2" || list[0].Name != "work" {
		t.Fatalf("list: %+v %v", list, down)
	}
	// Disconnect ends the caller's node-side clients.
	r.Disconnect(ctx, k1)
	waitFor(t, "client ended", func() bool {
		n2.mu.Lock()
		defer n2.mu.Unlock()
		for _, l := range n2.clients {
			if l == "k1" {
				return false
			}
		}
		return true
	})
}

func TestCancelReachesTheNode(t *testing.T) {
	n1 := newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	k1 := agentCaller("api:k1", "k1", 0)
	if res := route(r, context.Background(), k1, "session", `{"action":"create","name":"w"}`); !res.OK {
		t.Fatal(res.Error)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *tools.Result, 1)
	go func() { done <- route(r, ctx, k1, "wait", `{"session":"w","for":"text","value":"x"}`) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case name := <-n1.cancelled:
		if name != "w" {
			t.Fatalf("cancelled %q", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the node did not see the cancel")
	}
	if res := <-done; res == nil || res.Error == nil || res.Error.Code != tools.CodeCancelled {
		t.Fatalf("cancelled call: %+v", res)
	}
}

func TestDrainRestartAndFrontRestart(t *testing.T) {
	n1, n2 := newFakeNode(t), newFakeNode(t)
	r, st, pl := fakeFront(t, false, map[string]*fakeNode{"n1": n1, "n2": n2})
	k1 := agentCaller("api:k1", "k1", 0)
	ctx := context.Background()
	if res := route(r, r.WithPlacement(ctx, "n1", nil), k1, "session", `{"action":"create","name":"a"}`); !res.OK {
		t.Fatal(res.Error)
	}
	// n1 now has one session; n2 none. Drain n2: new sessions go to n1 all the same.
	if err := st.SetDraining("n2", true); err != nil {
		t.Fatal(err)
	}
	if err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if res := route(r, ctx, k1, "session", `{"action":"create","name":"b"}`); !res.OK || len(n1.callsOf("session")) != 2 {
		t.Fatalf("create while n2 drains: %+v", res)
	}
	waitFor(t, "draining event", func() bool { return strings.Contains(strings.Join(pl.types(), ","), EventNodeDraining) })
	// Draining keeps the node's sessions reachable; undrain takes new ones again.
	if err := st.SetDraining("n2", false); err != nil {
		t.Fatal(err)
	}
	_ = r.reload()

	// A new front over the same nodes finds the sessions again (routes rebuilt from the nodes).
	r2, _, _ := fakeRouterOn(t, st, false)
	if res := route(r2, ctx, k1, "snapshot", `{"session":"a"}`); res == nil || !res.OK || res.Session != "a" {
		t.Fatalf("after a front restart: %+v", res)
	}
	if res := route(r2, ctx, agentCaller("api:k2", "k2", 0), "snapshot", `{"session":"a"}`); res.Error == nil {
		t.Fatal("another tenant reaches a rebuilt route")
	}

	// n1 restarts: its sessions are gone, said so, and an event tells the operator.
	n1.mu.Lock()
	n1.instance, n1.held = "run-2", nil
	n1.clients = map[string]string{}
	n1.mu.Unlock()
	waitFor(t, "restart seen", func() bool { return strings.Contains(strings.Join(pl.types(), ","), EventNodeRestarted) })
	res := route(r, ctx, k1, "snapshot", `{"session":"a"}`)
	if res == nil || res.Error == nil || res.Error.Code != session.CodeNotFound || !strings.Contains(res.Error.Message, "restarted") {
		t.Fatalf("a session of a restarted node: %+v", res)
	}
}

func TestStreamRelaysAndReportsGap(t *testing.T) {
	n1 := newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	k1 := agentCaller("api:k1", "k1", 0)
	if res := route(r, context.Background(), k1, "session", `{"action":"create","name":"w"}`); !res.OK {
		t.Fatal(res.Error)
	}
	var mu sync.Mutex
	var out strings.Builder
	w := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	})
	text := func() string {
		mu.Lock()
		defer mu.Unlock()
		return out.String()
	}
	done := make(chan string, 1)
	go func() {
		reason, refused := r.Stream(context.Background(), k1, "w", StreamQuery{}, func() bool { return true }, w, func() error { return nil })
		if refused != nil {
			reason = "refused: " + string(refused.Error.Code)
		}
		done <- reason
	}()
	waitFor(t, "first event", func() bool { return strings.Contains(text(), "id: 1\n") })
	// The connection drops: the relay resumes after id 1.
	n1.mu.Lock()
	close(n1.dropStreams)
	n1.dropStreams = make(chan struct{})
	n1.mu.Unlock()
	waitFor(t, "resumed", func() bool { return strings.Contains(text(), "id: 2\n") })
	// The node restarts and drops the stream: a gap, and the stream ends.
	n1.mu.Lock()
	n1.instance = "run-2"
	close(n1.dropStreams)
	n1.mu.Unlock()
	select {
	case reason := <-done:
		if !strings.Contains(reason, "restarted") || !strings.Contains(text(), "event: gap\n") {
			t.Fatalf("reason %q, stream:\n%s", reason, text())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the stream did not end:\n%s", text())
	}
	// Another tenant's stream of the session is refused.
	if _, refused := r.Stream(context.Background(), agentCaller("api:k2", "k2", 0), "w", StreamQuery{}, func() bool { return true },
		w, func() error { return nil }); refused == nil || refused.Error.Code != session.CodeNotFound {
		t.Fatalf("another tenant's stream: %+v", refused)
	}
}

func TestNodeRefusingTheKeyIsUnreachable(t *testing.T) {
	n1 := newFakeNode(t)
	r, _, _ := fakeFront(t, false, map[string]*fakeNode{"n1": n1})
	k1 := agentCaller("api:k1", "k1", 0)
	if res := route(r, context.Background(), k1, "session", `{"action":"create","name":"w"}`); !res.OK {
		t.Fatal(res.Error)
	}
	n1.mu.Lock()
	n1.unauth = true
	n1.mu.Unlock()
	res := route(r, context.Background(), k1, "snapshot", `{"session":"w"}`)
	if res == nil || res.Error == nil || res.Error.Code != CodeNodeUnreachable || strings.Contains(res.Error.Message, "bad credentials") {
		t.Fatalf("a refused key: %+v", res)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
