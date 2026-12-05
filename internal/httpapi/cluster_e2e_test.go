package httpapi

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// nodePass is a secret handed over on a node. The front may never see it: it is in nothing the
// front sends or logs.
const nodePass = "N0de-Only-Secret-Value-77"

// clusterNode is a real service with Chrome on a loopback TLS listener and a front key.
type clusterNode struct {
	name     string
	base     string // https://127.0.0.1:port
	frontKey string
	keyID    string
	caPEM    []byte
	svc      *runtime.Service
	srv      *Server
	logs     *syncBuffer
	hc       *http.Client
	stopped  bool
	served   chan error
	ln       *killableListener
}

// killableListener lets a test cut a node off at once, as a machine that goes away: the listener
// and every connection close without an answer.
type killableListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (k *killableListener) Accept() (net.Conn, error) {
	c, err := k.Listener.Accept()
	if err == nil {
		k.mu.Lock()
		k.conns = append(k.conns, c)
		k.mu.Unlock()
	}
	return c, err
}

func (k *killableListener) kill() {
	_ = k.Listener.Close()
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, c := range k.conns {
		_ = c.Close()
	}
}

func testCert(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "reya node test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(priv)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	cert, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
	if err != nil {
		t.Fatal(err)
	}
	return cert, certPEM
}

func testDirs(t *testing.T) config.Dirs {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	return dirs
}

func startClusterNode(t *testing.T, name string, site *testsite.Site) *clusterNode {
	t.Helper()
	dirs := testDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Browser.Headless = "true"
	cfg.Secrets.Source = runtime.SourceHost
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	lo := chrometest.Options(t, site)
	headless := true
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, err := runtime.New(context.Background(), runtime.Options{
		Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Launch: lo, Headless: &headless, Logger: log,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	keys := apikey.Open(filepath.Join(dirs.Data, apikey.FileName))
	k, whole, err := keys.Create(apikey.Spec{Name: "front", Restrict: apikey.Restrictions{Front: true, Rate: 60000}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ForAgent(agent.New(svc), Options{AgentToken: agentTok, OperatorToken: opTok, Logger: log, Keys: keys, TLS: true})
	if err != nil {
		t.Fatal(err)
	}
	cert, caPEM := testCert(t)
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	n := &clusterNode{name: name, base: "https://" + l.Addr().String(), frontKey: whole, keyID: k.ID, caPEM: caPEM, svc: svc,
		srv: srv, logs: logs, served: make(chan error, 1),
		hc: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}}
	n.ln = &killableListener{Listener: l}
	go func() {
		n.served <- srv.Serve(tls.NewListener(n.ln, &tls.Config{Certificates: []tls.Certificate{cert}}))
	}()
	t.Cleanup(func() { n.stop(t) })
	return n
}

// stop shuts the node down: its server, then its browsers.
func (n *clusterNode) stop(t *testing.T) {
	if n.stopped {
		return
	}
	n.stopped = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = n.srv.Shutdown(ctx)
	<-n.served
	n.svc.Close(ctx)
}

// operator calls the node's own API with its operator token.
func (n *clusterNode) operator(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	hr, _ := http.NewRequest(method, n.base+path, rd)
	hr.Header.Set("Authorization", "Bearer "+opTok)
	if body != "" {
		hr.Header.Set("Content-Type", "application/json")
	}
	res, err := n.hc.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// clusterFront is a front over nodes: its own service runs no browser (cluster.local off, and its
// browser cannot be found), its router and its API.
type clusterFront struct {
	*e2eHTTP
	router *cluster.Router
	store  *cluster.Store
	keys   *apikey.Store
	dirs   config.Dirs
	stopFn func()
}

func startClusterFront(t *testing.T, nodes ...*clusterNode) *clusterFront {
	t.Helper()
	dirs := testDirs(t)
	store := cluster.OpenStore(dirs.Data)
	keyDir := t.TempDir()
	for _, n := range nodes {
		kf := filepath.Join(keyDir, n.name+".key")
		if err := os.WriteFile(kf, []byte(n.frontKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		key, err := cluster.ReadKeyFile(kf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Add(cluster.Node{Name: n.name, URL: n.base, DashboardURL: n.base + "/dashboard"}, key, n.caPEM); err != nil {
			t.Fatal(err)
		}
	}
	keys := apikey.Open(filepath.Join(dirs.Data, apikey.FileName))
	return startFrontOn(t, dirs, store, keys)
}

func startFrontOn(t *testing.T, dirs config.Dirs, store *cluster.Store, keys *apikey.Store) *clusterFront {
	t.Helper()
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Cluster.Local = false
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, err := runtime.New(context.Background(), runtime.Options{Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Logger: log,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{}, errors.New("the front must not launch a browser")
		}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := cluster.New(cluster.Options{Store: store, Local: false, HealthInterval: 200 * time.Millisecond,
		LocalMax: cfg.Sessions.Max, Publish: func(e events.Event) { svc.Bus().Publish(e) }, Logger: log,
		Tenant: func(label string) cluster.TenantState {
			switch {
			case keys.Err() != nil:
				return cluster.TenantUnsure
			case keys.Valid(label, -1):
				return cluster.TenantKnown
			}
			return cluster.TenantGone
		}})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(svc)
	ag.SetRouter(r)
	srv, err := ForAgent(ag, Options{AgentToken: agentTok, OperatorToken: opTok, Logger: log, Keys: keys, Cluster: r})
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	e := &e2eHTTP{t: t, base: "http://" + l.Addr().String(), svc: svc, logs: logs, seen: &syncBuffer{}, slow: 1, srv: srv}
	if os.Getenv("CI") != "" {
		e.slow = 3
	}
	f := &clusterFront{e2eHTTP: e, router: r, store: store, keys: keys, dirs: dirs}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-served
		r.Close(ctx)
		svc.Close(ctx)
	}
	f.stopFn = stop
	t.Cleanup(func() {
		stop()
		for name, s := range map[string]string{"a response of the front": e.seen.String(), "the front's log": logs.String()} {
			if strings.Contains(s, nodePass) {
				t.Errorf("the node's secret reached %s", name)
			}
			for _, n := range frontNodeKeys(t, store) {
				if strings.Contains(s, n) {
					t.Errorf("a node's key reached %s", name)
				}
			}
		}
	})
	eventually(t, 20*time.Second, "every node up", func() bool {
		for _, s := range r.Status() {
			if s.State != cluster.StateUp {
				return false
			}
		}
		return true
	})
	return f
}

func frontNodeKeys(t *testing.T, st *cluster.Store) []string {
	nodes, _ := st.Load()
	var out []string
	for _, n := range nodes {
		if k, err := st.Key(n.Name); err == nil {
			out = append(out, k)
		}
	}
	return out
}

// call runs a tool through the front with a credential and a client.
func (f *clusterFront) call(tok, client, tool string, args any) (int, envelope, string) {
	f.t.Helper()
	b, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second*f.slow)
	defer cancel()
	return f.do(ctx, "POST", "/v1/"+tool, tok, client, string(b))
}

func (f *clusterFront) mustCall(tok, client, tool string, args any) envelope {
	f.t.Helper()
	st, env, body := f.call(tok, client, tool, args)
	if st != 200 || !env.OK {
		f.t.Fatalf("%s %v: %d %s", tool, args, st, body)
	}
	return env
}

func (f *clusterFront) newClient(tok, name string) string {
	f.t.Helper()
	st, env, body := f.do(context.Background(), "POST", "/v1/clients", tok, "", `{"name":"`+name+`"}`)
	var d struct {
		Client string `json:"client"`
	}
	if st != 200 || json.Unmarshal(env.Data, &d) != nil || d.Client == "" {
		f.t.Fatalf("client: %d %s", st, body)
	}
	return d.Client
}

// A front places sessions of two API keys on two real nodes, drives a page on each, relays
// their events, keeps the keys apart, runs a batch and a replay on the right node, and has a
// secret resolved on its node without ever seeing it.
func TestClusterRealBrowsers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	posts := make(chan map[string]string, 8)
	site.HandleFunc("app.test", "GET /e2e/login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, e2eLogin)
	})
	site.HandleFunc("app.test", "POST /e2e/session", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		posts <- map[string]string{"email": r.PostForm.Get("email"), "password": r.PostForm.Get("password")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><title>Welcome</title><h1>Welcome %s</h1><p>Your password is %s</p>`,
			r.PostForm.Get("email"), r.PostForm.Get("password"))
	})
	n1, n2 := startClusterNode(t, "node-1", site), startClusterNode(t, "node-2", site)
	f := startClusterFront(t, n1, n2)
	_, keyA, err := f.keys.Create(apikey.Spec{Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	_, keyB, err := f.keys.Create(apikey.Spec{Name: "bravo"})
	if err != nil {
		t.Fatal(err)
	}
	ca, cb := f.newClient(keyA, "a"), f.newClient(keyB, "b")

	// Placement: one session on each node, by name.
	if st, env, body := f.do(context.Background(), "POST", "/v1/sessions", keyA, ca, `{"name":"work","node":"node-1"}`); st != 200 || !env.OK {
		t.Fatalf("alpha creates on node-1: %d %s", st, body)
	}
	if st, env, body := f.do(context.Background(), "POST", "/v1/sessions", keyB, cb, `{"name":"work","node":"node-2"}`); st != 200 || !env.OK {
		t.Fatalf("bravo creates on node-2 (the same name, another key): %d %s", st, body)
	}
	if st, env, body := f.do(context.Background(), "POST", "/v1/sessions", keyA, ca, `{"name":"x","node":"nope"}`); st != 503 ||
		env.Error == nil || env.Error.Code != string(cluster.CodeNoNodeAvailable) {
		t.Fatalf("an unknown node: %d %s", st, body)
	}
	if n1.svc.Manager().List(operatorCaller).Running != 1 || n2.svc.Manager().List(operatorCaller).Running != 1 {
		t.Fatal("the sessions are not one on each node")
	}
	if got := f.svc.Manager().List(operatorCaller).Sessions; len(got) != 0 {
		t.Fatalf("the front runs sessions itself: %+v", got)
	}

	// Drive a page on each.
	envA := f.mustCall(keyA, ca, "open", map[string]any{"url": "https://app.test/e2e/login", "session": "work"})
	envB := f.mustCall(keyB, cb, "open", map[string]any{"url": "https://app.test/e2e/login", "session": "work"})
	if envA.Session != "work" || envB.Session != "work" {
		t.Fatalf("sessions: %q %q", envA.Session, envB.Session)
	}
	_, snap, snapBody := f.call(keyA, ca, "snapshot", map[string]any{})
	if !snap.OK || !strings.Contains(snapBody, "Sign in") {
		t.Fatalf("snapshot through the front: %s", snapBody)
	}

	// Lists: each key sees its own session, with its node.
	_, list, body := f.do(context.Background(), "GET", "/v1/sessions", keyA, ca, "")
	var ld struct {
		Sessions []struct {
			ID, Name, Node string
		} `json:"sessions"`
	}
	if err := json.Unmarshal(list.Data, &ld); err != nil || len(ld.Sessions) != 1 || ld.Sessions[0].Node != "node-1" {
		t.Fatalf("alpha's list: %s", body)
	}
	idA := ld.Sessions[0].ID

	// Events through the front.
	sctx, stopStream := context.WithCancel(context.Background())
	hr, _ := http.NewRequestWithContext(sctx, "GET", f.base+"/v1/sessions/work/events?since=0", nil)
	hr.Header.Set("Authorization", "Bearer "+keyA)
	hr.Header.Set(ClientHeader, ca)
	res, err := http.DefaultClient.Do(hr)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("event stream: %v %v", err, res)
	}
	streamed := &syncBuffer{}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<22)
		for sc.Scan() {
			streamed.Write([]byte(sc.Text() + "\n"))
			f.seen.Write([]byte(sc.Text() + "\n"))
		}
	}()
	f.mustCall(keyA, ca, "click", map[string]any{"target": "h1"})
	eventually(t, 20*time.Second, "events relayed", func() bool {
		return strings.Contains(streamed.String(), "id: ") && strings.Contains(streamed.String(), "data: ")
	})
	stopStream()
	<-streamDone
	if strings.Contains(streamed.String(), "event: gap") {
		t.Errorf("a gap on a healthy node:\n%s", streamed.String())
	}

	// Tenant isolation: bravo and the agent token cannot reach alpha's session by name or id
	// (bravo's own "work" is another session on another node).
	cl := f.newClient(agentTok, "local")
	for _, who := range []struct{ tok, client string }{{keyB, cb}, {agentTok, cl}} {
		for _, ref := range []string{idA} {
			st, env, body := f.call(who.tok, who.client, "snapshot", map[string]any{"session": ref})
			if env.OK || st == 200 {
				t.Fatalf("another caller drove alpha's session %s: %s", ref, body)
			}
			if st, _, body := f.do(context.Background(), "GET", "/v1/sessions/"+ref, who.tok, who.client, ""); st == 200 {
				t.Fatalf("another caller read alpha's session: %s", body)
			}
			if st, _, body := f.do(context.Background(), "DELETE", "/v1/sessions/"+ref, who.tok, who.client, ""); st == 200 {
				t.Fatalf("another caller closed alpha's session: %s", body)
			}
			if st, _, body := f.do(context.Background(), "GET", "/v1/sessions/"+ref+"/events", who.tok, who.client, ""); st == 200 {
				t.Fatalf("another caller streamed alpha's events: %s", body)
			}
		}
	}
	_, envBR, _ := f.call(keyB, cb, "read", map[string]any{"session": "work", "format": "text"})
	if !envBR.OK {
		t.Fatalf("bravo reads its own work: %+v", envBR.Error)
	}
	if n1.svc.Manager().List(operatorCaller).Running != 1 {
		t.Fatal("alpha's session was touched")
	}
	// A forged tenant header on the node with an ordinary key is refused there; on the front
	// it is refused for every credential that is not a front key.
	hr2, _ := http.NewRequest("GET", f.base+"/v1/sessions", nil)
	hr2.Header.Set("Authorization", "Bearer "+keyA)
	hr2.Header.Set(cluster.TenantHeader, "local")
	if res, err := http.DefaultClient.Do(hr2); err != nil || res.StatusCode != 403 {
		t.Fatalf("an ordinary key with a tenant header: %v %v", err, res)
	} else {
		res.Body.Close()
	}

	// A batch runs on alpha's node.
	envBatch := f.mustCall(keyA, ca, "batch", map[string]any{"session": "work",
		"steps": []map[string]any{{"tool": "snapshot"}, {"tool": "click", "args": map[string]any{"target": "h1"}}}})
	if envBatch.Session != "work" {
		t.Fatalf("batch: %+v", envBatch)
	}

	// A secret handed over by the node's operator is typed on the node; the front never sees it.
	nodeID := ""
	for _, i := range n1.svc.Manager().List(operatorCaller).Sessions {
		nodeID = i.ID
	}
	if nodeID != idA {
		t.Fatalf("the front's id %s is not the node's %s", idA, nodeID)
	}
	secrets := `[{"name":"NODE_PASS","value":"` + nodePass + `","domains":["app.test"]}]`
	if st, body := n1.operator(t, "PUT", "/v1/sessions/"+nodeID+"/secrets", secrets); st != 200 {
		t.Fatalf("node operator hands over: %d %s", st, body)
	}
	// The front's operator cannot hand one over for a session on a node: it is the node's.
	if st, env, body := f.do(context.Background(), "PUT", "/v1/sessions/"+idA+"/secrets", opTok, "", secrets); st != 409 ||
		env.Error == nil || env.Error.Code != string(cluster.CodeSessionOnNode) {
		t.Fatalf("front operator hand-over: %d %s", st, body)
	}
	f.mustCall(keyA, ca, "fill", map[string]any{"fields": map[string]any{
		"input[name=email]": "ana@app.test", "input[name=password]": "<secret>NODE_PASS</secret>"},
		"submit": "button[type=submit]", "session": "work"})
	select {
	case p := <-posts:
		if p["password"] != nodePass {
			t.Fatal("the page did not receive the node's secret")
		}
	case <-time.After(30 * time.Second * f.slow):
		t.Fatal("the form was not posted")
	}
	f.mustCall(keyA, ca, "wait", map[string]any{"for": "text", "value": "Welcome ana@app.test", "timeout_ms": 20000, "session": "work"})
	if _, _, readBody := f.call(keyA, ca, "read", map[string]any{"format": "text", "session": "work"}); !strings.Contains(readBody, "[secret:NODE_PASS]") {
		t.Errorf("the page text through the front does not show the secret masked: %s", readBody)
	}

	// A replay saved and run on the node, through the front, by its own machine's agent.
	if st, env, body := f.do(context.Background(), "POST", "/v1/sessions", agentTok, cl, `{"name":"rec","node":"node-2"}`); st != 200 || !env.OK {
		t.Fatalf("local agent creates on node-2: %d %s", st, body)
	}
	f.mustCall(agentTok, cl, "open", map[string]any{"url": "https://app.test/e2e/login", "session": "rec"})
	f.mustCall(agentTok, cl, "fill", map[string]any{"target": "input[name=email]", "value": "rec@app.test", "session": "rec"})
	if envSave := f.mustCall(agentTok, cl, "record", map[string]any{"action": "save", "name": "app.test/flow", "session": "rec"}); envSave.Session != "rec" {
		t.Fatalf("save: %+v", envSave)
	}
	envRun := f.mustCall(agentTok, cl, "record", map[string]any{"action": "run", "name": "./app.test/flow", "session": "rec"})
	if !strings.Contains(string(envRun.Data), `"steps_ok"`) {
		t.Fatalf("run: %s", envRun.Data)
	}
	// An API key may not save or run replays, on a front as anywhere.
	if _, env, _ := f.call(keyA, ca, "record", map[string]any{"action": "run", "name": "./app.test/flow"}); env.OK {
		t.Fatal("an API key ran a replay")
	}

	// The front's operator sees each session's node; an API key's health does not.
	_, health := frontGet(t, f, "/health", opTok)
	if !strings.Contains(health, `"node-1"`) || !strings.Contains(health, `"nodes_up":2`) {
		t.Fatalf("operator health: %s", health)
	}
	if _, h := frontGet(t, f, "/health", keyA); strings.Contains(h, "node-1") {
		t.Fatalf("an API key sees the nodes: %s", h)
	}
	if _, h := frontGet(t, f, "/health", agentTok); strings.Contains(h, "node-1") {
		t.Fatalf("the agent token sees the nodes: %s", h)
	}
	if st, m := frontGet(t, f, "/metrics", opTok); st != 200 || !strings.Contains(m, `reya_node_up{node="node-1"} 1`) ||
		!strings.Contains(m, `reya_node_calls_total{node="node-1",outcome="ok"}`) {
		t.Fatalf("metrics: %d %s", st, m)
	}

	// Closing through the front closes on the node.
	if st, _, body := f.do(context.Background(), "DELETE", "/v1/sessions/work", keyB, cb, ""); st != 200 {
		t.Fatalf("bravo closes: %d %s", st, body)
	}
	eventually(t, 20*time.Second, "bravo's session closed on node-2", func() bool {
		for _, i := range n2.svc.Manager().List(operatorCaller).Sessions {
			if i.Name == "work" && i.State != "closed" {
				return false
			}
		}
		return true
	})

	// Node down mid-call: the call fails as NODE_UNREACHABLE, and so do later ones, without
	// the session being made again elsewhere.
	waitDone := make(chan envelope, 1)
	go func() {
		_, env, _ := f.call(keyA, ca, "wait", map[string]any{"for": "text", "value": "never on this page", "timeout_ms": 60000, "session": "work"})
		waitDone <- env
	}()
	time.Sleep(time.Second)
	n1.ln.kill()
	select {
	case env := <-waitDone:
		if env.OK || env.Error == nil || env.Error.Code != string(cluster.CodeNodeUnreachable) {
			t.Fatalf("a call cut by its node going down: %+v", env.Error)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("a call to a node that went down did not end")
	}
	eventually(t, 20*time.Second, "node-1 down", func() bool {
		for _, s := range f.router.Status() {
			if s.Name == "node-1" {
				return s.State == cluster.StateDown
			}
		}
		return false
	})
	if _, env, _ := f.call(keyA, ca, "snapshot", map[string]any{"session": "work"}); env.Error == nil || env.Error.Code != string(cluster.CodeNodeUnreachable) {
		t.Fatalf("a call to a session on a node that is down: %+v", env)
	}
	_, list, body = f.do(context.Background(), "GET", "/v1/sessions", keyA, ca, "")
	if !strings.Contains(body, `"unreachable_nodes":["node-1"]`) {
		t.Fatalf("a list with a node down is not marked partial: %s", body)
	}
	if n2.svc.Manager().List(operatorCaller).Running > 1 {
		t.Fatal("alpha's session was made again on node-2")
	}
}

func frontGet(t *testing.T, f *clusterFront, path, tok string) (int, string) {
	t.Helper()
	hr, _ := http.NewRequest("GET", f.base+path, nil)
	hr.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	f.seen.Write(b)
	return res.StatusCode, string(b)
}
