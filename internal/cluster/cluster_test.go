package cluster

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const testKey = "rbk_test_secret_value_0123456789"

func writeKey(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, "front.key")
	if err := os.WriteFile(p, []byte(testKey+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStoreKeepsKeysPrivate(t *testing.T) {
	dir := privDir(t)
	st := OpenStore(dir)
	key, err := ReadKeyFile(writeKey(t, t.TempDir(), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	n, err := st.Add(Node{Name: "node-1", URL: "https://Node-1.example:7777/", Labels: map[string]string{"region": "eu"}}, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n.URL != "https://node-1.example:7777" || n.Weight != 1 {
		t.Fatalf("node not normalised: %+v", n)
	}
	for _, p := range []string{st.Path(), st.keyPath("node-1")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if permtest.Perm(t, p) != 0o600 {
			t.Errorf("%s has mode %#o, want 0600", p, fi.Mode().Perm())
		}
	}
	fi, err := os.Stat(filepath.Join(dir, KeyDir))
	if err != nil || permtest.Perm(t, filepath.Join(dir, KeyDir)) != 0o700 {
		t.Fatalf("key dir mode: %v %v", fi, err)
	}
	b, _ := os.ReadFile(st.Path())
	if strings.Contains(string(b), testKey) {
		t.Fatal("the node file holds the key")
	}
	got, err := st.Key("node-1")
	if err != nil || got != testKey {
		t.Fatalf("Key = %q, %v", got, err)
	}
	nodes, err := st.Load()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("Load = %v, %v", nodes, err)
	}
	if out, _ := json.Marshal(nodes); strings.Contains(string(out), testKey) {
		t.Fatal("a node's JSON holds its key")
	}
	if _, err := st.Add(Node{Name: "node-1", URL: "https://other.example"}, key, nil); err == nil {
		t.Fatal("a second node with the same name was added")
	}
	if _, err := st.Add(Node{Name: "node-2", URL: "https://node-1.example:7777"}, key, nil); err == nil {
		t.Fatal("a second node with the same address was added")
	}
	if err := st.SetDraining("node-1", true); err != nil {
		t.Fatal(err)
	}
	if nodes, _ := st.Load(); !nodes[0].Draining {
		t.Fatal("drain was not stored")
	}
	if err := st.Remove("node-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.keyPath("node-1")); !os.IsNotExist(err) {
		t.Fatal("removing a node left its key")
	}
	if err := st.Remove("node-1"); err != ErrNotFound {
		t.Fatalf("Remove of a missing node: %v", err)
	}
}

func TestReadKeyFileRefusesOpenFilesAndLinks(t *testing.T) {
	dir := t.TempDir()
	open := writeKey(t, dir, 0o644)
	if _, err := ReadKeyFile(open); err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("a key file readable by others: %v", err)
	}
	dir2 := t.TempDir()
	good := writeKey(t, dir2, 0o600)
	link := filepath.Join(dir2, "link.key")
	permtest.Symlink(t, good, link)
	if _, err := ReadKeyFile(link); err == nil {
		t.Fatal("a key file behind a link was read")
	}
	two := filepath.Join(dir2, "two.key")
	_ = os.WriteFile(two, []byte("a b\n"), 0o600)
	if _, err := ReadKeyFile(two); err == nil {
		t.Fatal("a file with two words was taken as a key")
	}
	if _, err := ReadKeyFile(dir2); err == nil {
		t.Fatal("a directory was taken as a key file")
	}
}

func TestStoreRefusesDamagedKeyFile(t *testing.T) {
	dir := privDir(t)
	st := OpenStore(dir)
	if _, err := st.Add(Node{Name: "n1", URL: "https://n1.example"}, testKey, nil); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(st.keyPath("n1"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := st.Key("n1")
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("Key of a file open to others: %v", err)
	}
}

func TestCheckURL(t *testing.T) {
	ok := map[string]string{
		"https://a.example":       "https://a.example",
		"https://A.example:9/":    "https://a.example:9",
		"http://127.0.0.1:7777":   "http://127.0.0.1:7777",
		"http://localhost:1":      "http://localhost:1",
		"http://[::1]:7777":       "http://[::1]:7777",
		"HTTPS://b.example:443":   "https://b.example:443",
		" https://c.example:80 ":  "https://c.example:80",
		"https://10.0.0.1:7777/":  "https://10.0.0.1:7777",
		"https://d.example:12345": "https://d.example:12345",
	}
	for in, want := range ok {
		got, err := CheckURL(in, false)
		if err != nil || got != want {
			t.Errorf("CheckURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"http://a.example", "http://10.0.0.1:7777", "ftp://a.example", "https://user:pw@a.example",
		"https://a.example/path", "https://a.example?x=1", "https://a.example#f", "a.example:7777", "", "https://",
	} {
		if _, err := CheckURL(in, false); err == nil {
			t.Errorf("CheckURL(%q) was accepted", in)
		}
	}
	if _, err := CheckURL("http://a.example", true); err != nil {
		t.Errorf("--insecure-http was not honoured: %v", err)
	}
	if _, err := CheckURL("https://user@a.example", true); err == nil {
		t.Error("a user name was accepted with --insecure-http")
	}
}

func TestNamesAndLabels(t *testing.T) {
	for _, n := range []string{"a", "node-1", "x9", strings.Repeat("a", 32)} {
		if !ValidName(n) {
			t.Errorf("ValidName(%q) = false", n)
		}
	}
	for _, n := range []string{"", "local", "-a", "A", "a_b", "a.b", strings.Repeat("a", 33), "a/b"} {
		if ValidName(n) {
			t.Errorf("ValidName(%q) = true", n)
		}
	}
	for _, l := range []string{"local", "k_abc123", "a", "a-b"} {
		if !ValidLabel(l) {
			t.Errorf("ValidLabel(%q) = false", l)
		}
	}
	for _, l := range []string{"", "a/b", "A", "-a", "a b", "a\nb", strings.Repeat("a", 65), "../x", "a:b"} {
		if ValidLabel(l) {
			t.Errorf("ValidLabel(%q) = true", l)
		}
	}
	if NodeTenant("k1", "local") != "k1/local" {
		t.Fatal("NodeTenant")
	}
	m, err := ParseLabels(" region=eu , gpu=yes,")
	if err != nil || m["region"] != "eu" || m["gpu"] != "yes" || len(m) != 2 {
		t.Fatalf("ParseLabels = %v, %v", m, err)
	}
	for _, s := range []string{"region", "=x", "a=b=c", "a=b c", "A B=c"} {
		if _, err := ParseLabels(s); err == nil {
			t.Errorf("ParseLabels(%q) was accepted", s)
		}
	}
	if _, err := OpenStore(privDir(t)).Add(Node{Name: "local", URL: "https://a.example"}, testKey, nil); err == nil {
		t.Fatal(`a node named "local" was added`)
	}
}

// ---- router internals ----

type pubLog struct {
	mu  sync.Mutex
	evs []events.Event
}

func (p *pubLog) publish(e events.Event) {
	p.mu.Lock()
	p.evs = append(p.evs, e)
	p.mu.Unlock()
}

func (p *pubLog) types() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, e := range p.evs {
		out = append(out, e.Type)
	}
	return out
}

func testRouter(local bool, nodes ...*nodeState) (*Router, *pubLog) {
	pl := &pubLog{}
	r := &Router{o: Options{Local: local, HealthInterval: time.Second, LocalMax: 4,
		LocalFind:      func(session.Caller, string) bool { return false },
		LocalCount:     func(string) int { return 0 },
		LocalProfile:   func(string) bool { return false },
		Tenant:         knownTenants("k1", "k2"),
		MaxNodeClients: 64, CallLimit: time.Minute,
		Publish: pl.publish},
		nodes: map[string]*nodeState{}, table: map[string]map[string]*entry{}, callers: map[string]*callerState{},
		reserved: map[string]int{}, pending: map[string]int{}, tombs: map[string]tomb{}, ending: map[string]map[string]bool{},
		endWake: make(chan struct{}, 1)}
	r.log = discardLogger()
	r.met = newRouterMetrics(r)
	r.ctx, r.cancel = context.WithCancel(context.Background())
	for _, ns := range nodes {
		if ns.cfg.Weight == 0 {
			ns.cfg.Weight = 1
		}
		if ns.wake == nil {
			ns.wake = make(chan struct{}, 1)
		}
		ns.stop = func() {}
		r.nodes[ns.cfg.Name] = ns
	}
	return r, pl
}

func upNode(name string, sessions, limit int) *nodeState {
	return &nodeState{cfg: Node{Name: name}, state: StateUp, known: true,
		info: NodeInfo{Instance: "i-" + name, Sessions: sessions, Limit: limit, HeadlessDefault: true}}
}

func waitTypes(t *testing.T, pl *pubLog, want ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := strings.Join(pl.types(), ",")
		if got == strings.Join(want, ",") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("events = %q, want %q", got, strings.Join(want, ","))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func agentCaller(owner, tenant string, max int) session.Caller {
	c := session.Caller{Owner: owner, Tenant: tenant}
	if tenant != "" {
		c.Limits = &session.Limits{MaxSessions: max}
	}
	return c
}

func codeOf(err *action.Error) action.Code {
	if err == nil {
		return ""
	}
	return err.Code
}

func TestPlacementLeastLoadedByWeight(t *testing.T) {
	a, b := upNode("a", 4, 10), upNode("b", 1, 10)
	r, _ := testRouter(false, a, b)
	c := agentCaller("o1", "", 0)
	if node, err := placeT(r, c, want{}); err != nil || node != "b" {
		t.Fatalf("place = %q, %v; want b", node, err)
	}
	a.cfg.Weight = 10 // (4+1)/(10*10) < (1+1)/10
	if node, _ := placeT(r, c, want{}); node != "a" {
		t.Fatalf("place with weight = %q; want a", node)
	}
	// Placements in flight count.
	a.cfg.Weight = 1
	b.info.Sessions = 4
	r.mu.Lock()
	release := r.reserveLocked("local", "a", "x")
	r.mu.Unlock()
	if node, _ := placeT(r, c, want{}); node != "b" {
		t.Fatalf("place with one in flight on a = %q; want b", node)
	}
	release()
	if len(r.pending) != 0 || len(r.reserved) != 0 {
		t.Fatal("reserve did not release")
	}
}

func TestPlacementFilters(t *testing.T) {
	a, b := upNode("a", 0, 10), upNode("b", 5, 10)
	b.cfg.Labels = map[string]string{"region": "eu"}
	r, _ := testRouter(false, a, b)
	c := agentCaller("o1", "", 0)
	if node, _ := placeT(r, c, want{labels: map[string]string{"region": "eu"}}); node != "b" {
		t.Fatalf("labels: %q", node)
	}
	if _, err := placeT(r, c, want{labels: map[string]string{"region": "us"}}); codeOf(err) != CodeNoNodeAvailable ||
		!strings.Contains(err.Message, "no matching labels") {
		t.Fatalf("labels none: %v", err)
	}
	a.cfg.Draining = true
	if node, _ := placeT(r, c, want{}); node != "b" {
		t.Fatalf("draining a: %q", node)
	}
	a.cfg.Draining = false
	a.state = StateDown
	if node, _ := placeT(r, c, want{}); node != "b" {
		t.Fatalf("a down: %q", node)
	}
	a.state = StateUp
	headed := false
	b.info.Headed = true
	if node, _ := placeT(r, c, want{headless: &headed}); node != "b" {
		t.Fatalf("headed: %q", node)
	}
	b.info.Headed = false
	if _, err := placeT(r, c, want{headless: &headed}); codeOf(err) != CodeNoNodeAvailable || !strings.Contains(err.Message, "no window") {
		t.Fatalf("headed none: %v", err)
	}
	// Capacity: the node's limit, and the front's cap for it.
	a.info.Sessions = 10
	if node, _ := placeT(r, c, want{}); node != "b" {
		t.Fatalf("a full: %q", node)
	}
	b.cfg.MaxSessions = 1
	r.table["local"] = map[string]*entry{"s_1": {node: "b", id: "s_1", name: "x", label: "local"}}
	if _, err := placeT(r, c, want{}); codeOf(err) != CodeNoNodeAvailable || !strings.Contains(err.Message, "full") {
		t.Fatalf("all full: %v", err)
	}
	// Named node.
	a.info.Sessions = 0
	if node, _ := placeT(r, c, want{node: "a"}); node != "a" {
		t.Fatalf("named node: %q", node)
	}
	if _, err := placeT(r, c, want{node: "zz"}); codeOf(err) != CodeNoNodeAvailable {
		t.Fatalf("unknown node: %v", err)
	}
	if _, err := placeT(r, c, want{node: "local"}); codeOf(err) != CodeNoNodeAvailable {
		t.Fatalf("local without cluster.local: %v", err)
	}
}

func TestPlacementProfilesAndLocal(t *testing.T) {
	a, b := upNode("a", 0, 10), upNode("b", 9, 10)
	b.info.Profiles = []string{"shop"}
	r, _ := testRouter(true, a, b)
	c := agentCaller("o1", "", 0)
	if node, _ := placeT(r, c, want{profile: "shop"}); node != "b" {
		t.Fatalf("profile goes to its node: %q", node)
	}
	b.state = StateDown
	if _, err := placeT(r, c, want{profile: "shop"}); codeOf(err) != CodeNoNodeAvailable || !strings.Contains(err.Message, "lives on b") {
		t.Fatalf("profile node down: %v", err)
	}
	a.state = StateDown
	if node, err := placeT(r, c, want{}); err != nil || node != "" {
		t.Fatalf("local fallback: %q %v", node, err)
	}
	if _, err := placeT(r, c, want{labels: map[string]string{"gpu": "1"}}); codeOf(err) != CodeNoNodeAvailable {
		t.Fatalf("labels never fall back to the front: %v", err)
	}
	if node, err := placeT(r, c, want{node: "local"}); err != nil || node != "" {
		t.Fatalf("node=local: %q %v", node, err)
	}
	r2, _ := testRouter(false)
	if _, err := placeT(r2, c, want{}); codeOf(err) != CodeNoNodeAvailable || !strings.Contains(err.Message, "no nodes") {
		t.Fatalf("no nodes, no local: %v", err)
	}
}

func TestPlacementKeyLimitsClusterWide(t *testing.T) {
	a, b := upNode("a", 0, 10), upNode("b", 0, 10)
	r, _ := testRouter(false, a, b)
	c := agentCaller("o1", "k1", 2)
	r.table["k1"] = map[string]*entry{"s_1": {node: "a", id: "s_1", name: "one", label: "k1"}}
	r.table["k2"] = map[string]*entry{"s_2": {node: "a", id: "s_2", name: "x", label: "k2"},
		"s_3": {node: "b", id: "s_3", name: "y", label: "k2"}}
	if _, err := placeT(r, c, want{}); err != nil {
		t.Fatalf("second session refused: %v", err)
	}
	r.table["k1"]["s_4"] = &entry{node: "b", id: "s_4", name: "two", label: "k1"}
	if _, err := placeT(r, c, want{}); codeOf(err) != session.CodeLimit {
		t.Fatalf("third session: %v", err)
	}
	// Sessions the key runs on the front count too.
	delete(r.table["k1"], "s_4")
	r.o.LocalCount = func(tenant string) int {
		if tenant == "k1" {
			return 1
		}
		return 0
	}
	if _, err := placeT(r, c, want{}); codeOf(err) != session.CodeLimit {
		t.Fatalf("front's sessions not counted: %v", err)
	}
	r.o.LocalCount = func(string) int { return 0 }
	// Names are per tenant, and taken by creates in flight.
	if _, err := placeT(r, c, want{name: "one", explicit: true}); codeOf(err) != session.CodeExists {
		t.Fatalf("existing name: %v", err)
	}
	if _, err := placeT(r, c, want{name: "x", explicit: true}); err != nil {
		t.Fatalf("another tenant's name: %v", err)
	}
	r.mu.Lock()
	rel := r.reserveLocked("k1", "a", "new")
	r.mu.Unlock()
	if _, err := placeT(r, c, want{name: "new", explicit: true}); codeOf(err) != session.CodeExists {
		t.Fatalf("name in flight: %v", err)
	}
	rel()
	// Profiles of the key.
	c.Limits.Profiles = []string{"mine"}
	if _, err := placeT(r, c, want{profile: "other"}); codeOf(err) != session.CodeProfileNotAllowed {
		t.Fatalf("profile not allowed: %v", err)
	}
	// The default share is half of the cluster's capacity.
	c.Limits = &session.Limits{}
	r.table["k1"] = map[string]*entry{}
	for i := range 10 {
		id := "s_" + string(rune('a'+i))
		r.table["k1"][id] = &entry{node: "a", id: id, name: id, label: "k1"}
	}
	if _, err := placeT(r, c, want{}); codeOf(err) != session.CodeLimit {
		t.Fatalf("default share: %v", err)
	}
}

func TestTenantsCannotReachEachOthersSessions(t *testing.T) {
	a := upNode("a", 0, 10)
	r, _ := testRouter(false, a)
	syncT(r, "a", []HeldSession{
		{ID: "s_aaa", Name: "alpha", Label: "k1"},
		{ID: "s_bbb", Name: "beta", Label: "k2"},
		{ID: "s_bad", Name: "bad", Label: "../k1"},
		{ID: "", Name: "noid", Label: "k1"},
	})
	k1, k2, local := agentCaller("o1", "k1", 0), agentCaller("o2", "k2", 0), agentCaller("o3", "", 0)
	if !r.Remote(k1, "alpha") || !r.Remote(k1, "s_aaa") || !r.Remote(k1, "ALPHA") {
		t.Fatal("k1 does not find its own session")
	}
	for _, ref := range []string{"beta", "s_bbb", "bad", "s_bad", "noid"} {
		if r.Remote(k1, ref) {
			t.Fatalf("k1 reaches %q", ref)
		}
	}
	if r.Remote(k2, "alpha") || r.Remote(k2, "s_aaa") || r.Remote(local, "alpha") {
		t.Fatal("another tenant reaches k1's session")
	}
	// A routed call naming another tenant's session is answered as not found, and is not
	// forwarded (the router has no client to forward with: a forward would fail differently).
	res := r.Route(context.Background(), k2, "snapshot", &tools.Call{Args: json.RawMessage(`{"session":"s_aaa"}`)})
	if res == nil || res.Error == nil || res.Error.Code != session.CodeNotFound {
		t.Fatalf("cross-tenant route = %+v", res)
	}
	// Learning from an answer never takes a label that is not valid.
	r.mu.Lock()
	r.learnLocked("k1/x", "a", "evil", "s_evil")
	r.learnLocked("", "a", "evil", "s_evil")
	r.mu.Unlock()
	if len(r.table["k1/x"]) != 0 || len(r.table[""]) != 0 {
		t.Fatal("an invalid label was learnt")
	}
	// The operator's lookup finds any tenant's session, with the node.
	if n, _, ok := r.Where("s_bbb"); !ok || n != "a" {
		t.Fatalf("Where = %q %v", n, ok)
	}
}

func TestSessionGoneIsSaidWhy(t *testing.T) {
	a := upNode("a", 0, 10)
	r, _ := testRouter(false, a)
	c := agentCaller("o1", "k1", 0)
	syncT(r, "a", []HeldSession{{ID: "s_aaa", Name: "alpha", Label: "k1"}})
	syncT(r, "a", nil)
	r.lastSync = time.Now() // no resync: the router has no clients
	res := r.Route(context.Background(), c, "snapshot", &tools.Call{Args: json.RawMessage(`{"session":"alpha"}`)})
	if res == nil || res.Error == nil || res.Error.Code != session.CodeNotFound || !strings.Contains(res.Error.Message, "closed on its node a") {
		t.Fatalf("gone session = %+v", res)
	}
	syncT(r, "a", []HeldSession{{ID: "s_bbb", Name: "beta", Label: "k1"}})
	a.state = StateDown
	res = r.Route(context.Background(), c, "snapshot", &tools.Call{Args: json.RawMessage(`{"session":"beta"}`)})
	if res == nil || res.Error == nil || res.Error.Code != CodeNodeUnreachable {
		t.Fatalf("session on a node that is down = %+v", res)
	}
}

func TestHealthThresholdsAndBackoff(t *testing.T) {
	ns := &nodeState{cfg: Node{Name: "a"}, state: StateUnknown}
	r, pl := testRouter(false, ns)
	ok := NodeInfo{Instance: "i1", Limit: 5}
	if d := r.apply(ns, ok, nil); d != time.Second || ns.state != StateUp {
		t.Fatalf("first good check: %v %s", d, ns.state)
	}
	waitTypes(t, pl, EventNodeUp)
	fail := context.DeadlineExceeded
	if d := r.apply(ns, NodeInfo{}, fail); ns.state != StateUp || d != 2*time.Second {
		t.Fatalf("one failure: %s %v", ns.state, d)
	}
	if d := r.apply(ns, NodeInfo{}, fail); ns.state != StateDown || d != 4*time.Second {
		t.Fatalf("two failures: %s %v", ns.state, d)
	}
	waitTypes(t, pl, EventNodeUp, EventNodeDown)
	var d time.Duration
	for range 10 {
		d = r.apply(ns, NodeInfo{}, fail)
	}
	if d != maxBackoff {
		t.Fatalf("backoff = %v, want %v", d, maxBackoff)
	}
	if r.apply(ns, ok, nil); ns.state != StateDown {
		t.Fatal("one good check brought a node back")
	}
	if ns.backoff != 0 {
		t.Fatal("a good check did not reset the backoff")
	}
	r.apply(ns, NodeInfo{}, fail)
	r.apply(ns, ok, nil)
	if ns.state != StateDown {
		t.Fatal("flapping brought the node back")
	}
	r.apply(ns, ok, nil)
	if ns.state != StateUp {
		t.Fatal("two good checks in a row did not bring the node back")
	}
	waitTypes(t, pl, EventNodeUp, EventNodeDown, EventNodeUp)
}

func TestNodeRestartDropsItsSessions(t *testing.T) {
	ns := upNode("a", 0, 5)
	r, pl := testRouter(false, ns)
	ns.known = false // the front just started: the first answer rebuilds the routes
	r.apply(ns, NodeInfo{Instance: ns.info.Instance, Held: []HeldSession{{ID: "s_1", Name: "one", Label: "k1"}}}, nil)
	r.callers["o1"] = &callerState{label: "k1", clients: map[string]*remoteClient{"a": {id: "c1"}}}
	if len(r.table["k1"]) != 1 {
		t.Fatal("sync did not learn the session")
	}
	r.apply(ns, NodeInfo{Instance: "i-new"}, nil)
	if len(r.table["k1"]) != 0 {
		t.Fatal("a restarted node's sessions are still routed")
	}
	if len(r.callers["o1"].clients) != 0 {
		t.Fatal("node-side clients of a restarted node are kept")
	}
	if _, ok := r.tombs[refKey("k1", "one")]; !ok {
		t.Fatal("no tombstone for the lost session")
	}
	waitTypes(t, pl, EventNodeRestarted)
	pl.mu.Lock()
	data := string(pl.evs[0].Data)
	sess := pl.evs[0].Session
	pl.mu.Unlock()
	if sess != "" || !strings.Contains(data, `"node":"a"`) {
		t.Fatalf("restart event: session %q data %s", sess, data)
	}
}

func TestDrainEventOnReload(t *testing.T) {
	dir := privDir(t)
	st := OpenStore(dir)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if _, err := st.Add(Node{Name: "a", URL: srv.URL}, testKey, nil); err != nil {
		t.Fatal(err)
	}
	pl := &pubLog{}
	r, err := New(Options{Store: st, HealthInterval: time.Hour, Publish: pl.publish})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	if err := st.SetDraining("a", true); err != nil {
		t.Fatal(err)
	}
	if err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if !r.nodes["a"].cfg.Draining {
		t.Fatal("drain not applied")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(strings.Join(pl.types(), ","), EventNodeDraining) {
		if time.Now().After(deadline) {
			t.Fatalf("no draining event: %v", pl.types())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A removed node's routes go.
	r.mu.Lock()
	r.table["k1"] = map[string]*entry{"s_1": {node: "a", id: "s_1", name: "one", label: "k1"}}
	r.mu.Unlock()
	if err := st.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if len(r.table["k1"]) != 0 || len(r.nodes) != 0 {
		t.Fatal("a removed node is still routed")
	}
}

// TestKeyNeverInErrorsOrStatus runs the front's requests against a node that refuses them and
// one that is not there, and checks that the key appears in no error, status or metric.
func TestKeyNeverInErrorsOrStatus(t *testing.T) {
	var gotAuth, gotTenant string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth, gotTenant = r.Header.Get("Authorization"), r.Header.Get(TenantHeader)
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"UNAUTHORIZED","message":"bad key"}}`))
	}))
	defer srv.Close()
	dir := privDir(t)
	st := OpenStore(dir)
	if _, err := st.Add(Node{Name: "a", URL: srv.URL}, testKey, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Add(Node{Name: "b", URL: "http://127.0.0.1:1"}, testKey, nil); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{"a", "b"} {
		_, err := st.Probe(ctx, name)
		if err == nil || strings.Contains(err.Error(), testKey) {
			t.Fatalf("probe %s: %v", name, err)
		}
	}
	mu.Lock()
	if gotAuth != "Bearer "+testKey || gotTenant != LocalLabel {
		t.Fatalf("the node got Authorization %q, tenant %q", gotAuth, gotTenant)
	}
	mu.Unlock()
	nodes, _ := st.Load()
	cl, err := newNodeClient(nodes[0], testKey, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.do(ctx, http.MethodGet, "/redirect", nil, "local", "", nil, nil); err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("a redirect was followed or leaked: %v", err)
	}
	r, err := New(Options{Store: st, HealthInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := r.Status()
		if len(st) == 2 && st[0].State == StateDown && st[1].State == StateDown {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("nodes did not go down: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := json.Marshal(r.Health())
	var m strings.Builder
	r.WriteMetrics(&m)
	res := r.Route(ctx, agentCaller("o1", "", 0), "session", &tools.Call{Args: json.RawMessage(`{"action":"create","name":"x"}`)})
	rb, _ := json.Marshal(res)
	for what, s := range map[string]string{"health": string(b), "metrics": m.String(), "result": string(rb)} {
		if strings.Contains(s, testKey) {
			t.Fatalf("the key is in the %s: %s", what, s)
		}
	}
	if res == nil || res.Error == nil || res.Error.Code != CodeNoNodeAvailable {
		t.Fatalf("create with every node down = %s", rb)
	}
	if !strings.Contains(m.String(), `reya_node_up{node="a"} 0`) {
		t.Fatalf("metrics: %s", m.String())
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// privDir is a data directory as the service makes it: closed to other users.
func privDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := permtest.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// placeT places and releases at once (the reservation is tested on its own).
func placeT(r *Router, c session.Caller, w want) (string, *action.Error) {
	node, release, err := r.place(c, w)
	release()
	return node, err
}

// syncT applies a node's report as a rebuild would (adopting what it reports).
func syncT(r *Router, node string, held []HeldSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncLocked(node, held, true)
}

func knownTenants(labels ...string) func(string) TenantState {
	return func(l string) TenantState {
		for _, k := range labels {
			if k == l {
				return TenantKnown
			}
		}
		return TenantGone
	}
}
