package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// The tenant header: only a front key may send it, and it must send one valid label; the label
// becomes part of the tenant, so a front's tenants are apart from each other, from the front key's
// other labels and from every other caller.
func TestTenantHeader(t *testing.T) {
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := apikey.Open(filepath.Join(dir, apikey.FileName))
	fk, front, err := st.Create(apikey.Spec{Name: "front", Restrict: apikey.Restrictions{Front: true}})
	if err != nil {
		t.Fatal(err)
	}
	nk, normal, err := st.Create(apikey.Spec{Name: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.NodeInfo = func(k apikey.Key) cluster.NodeInfo {
			return cluster.NodeInfo{Instance: "i-1", Held: []cluster.HeldSession{}, Profiles: []string{}}
		}
	})
	hdr := func(v string) map[string]string { return map[string]string{cluster.TenantHeader: v} }
	refused := func(what string, r resp) {
		t.Helper()
		if r.status != 403 || r.code() != string(cluster.CodeTenantNotAllowed) {
			t.Fatalf("%s: %d %s", what, r.status, r.body)
		}
	}
	// Every credential that is not a front key is refused with the header, whatever its value.
	for name, tok := range map[string]string{"normal key": normal, "agent token": agentTok, "operator token": opTok} {
		for _, v := range []string{"local", "", fk.ID + "/x"} {
			refused(name+" "+v, f.do(req{method: "POST", path: "/v1/clients", token: tok, header: hdr(v)}))
		}
		refused(name+" health", f.do(req{method: "GET", path: "/v1/auth", token: tok, header: hdr("local")}))
	}
	// A front key must send one valid label.
	refused("front without", f.do(req{method: "POST", path: "/v1/clients", token: front}))
	for _, v := range []string{"", "A", "a/b", "../x", "a b", strings.Repeat("a", 65), nk.ID + "/x"} {
		refused("front "+v, f.do(req{method: "POST", path: "/v1/clients", token: front, header: hdr(v)}))
	}
	// A valid label: the tenant is the key's id and the label.
	newClient := func(label string) string {
		r := f.do(req{method: "POST", path: "/v1/clients", token: front, header: hdr(label)})
		var d struct {
			Client string `json:"client"`
		}
		if r.status != 200 || json.Unmarshal(r.env.Data, &d) != nil || d.Client == "" {
			t.Fatalf("front client %s: %d %s", label, r.status, r.body)
		}
		return d.Client
	}
	ca := newClient("alpha")
	r := f.do(req{method: "POST", path: "/v1/whoami", token: front, client: ca, header: hdr("alpha"), body: `{"text":"x"}`})
	if !strings.Contains(string(r.env.Data), `"tenant":"`+fk.ID+`/alpha"`) {
		t.Fatalf("tenant of a front label: %s", r.body)
	}
	// A client made for one label is unknown under another.
	r = f.do(req{method: "POST", path: "/v1/whoami", token: front, client: ca, header: hdr("beta"), body: `{"text":"x"}`})
	if r.status == 200 {
		t.Fatalf("a client used under another label: %s", r.body)
	}
	// The normal key's tenant is its bare id: no label of the front key can reach it.
	cn := f.do(req{method: "POST", path: "/v1/clients", token: normal})
	var d struct {
		Client string `json:"client"`
	}
	_ = json.Unmarshal(cn.env.Data, &d)
	r = f.do(req{method: "POST", path: "/v1/whoami", token: normal, client: d.Client, body: `{"text":"x"}`})
	if !strings.Contains(string(r.env.Data), `"tenant":"`+nk.ID+`"`) {
		t.Fatalf("normal key tenant: %s", r.body)
	}
	// The front key is told about the node; a normal key is not.
	r = f.do(req{method: "GET", path: "/v1/auth", token: front, header: hdr("local")})
	if !strings.Contains(string(r.env.Data), `"instance":"i-1"`) {
		t.Fatalf("front's auth: %s", r.body)
	}
	if r := f.do(req{method: "GET", path: "/v1/auth", token: normal}); strings.Contains(string(r.env.Data), `"node"`) {
		t.Fatalf("a normal key is told about the node: %s", r.body)
	}
	// A front key is an agent: the operator's routes refuse it.
	if r := f.do(req{method: "GET", path: "/metrics", token: front, header: hdr("local")}); r.status != 403 {
		t.Fatalf("front key on /metrics: %d %s", r.status, r.body)
	}
	// Replays are the front's own machine's: refused under any other label.
	if r := f.do(req{method: "POST", path: "/v1/record", token: front, client: newClient("beta"), header: hdr("beta"),
		body: `{"action":"run","name":"x"}`}); r.code() != "TOOL_DISABLED" {
		t.Fatalf("record under a key's label: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/record", token: front, client: newClient("local"), header: hdr("local"),
		body: `{"action":"run","name":"x"}`}); r.code() == "TOOL_DISABLED" {
		t.Fatalf("record under the front's own label: %d %s", r.status, r.body)
	}
}

// Without nodes, nothing of the front exists: a session create with placement fields is refused
// by the session tool as any unknown argument is, and the health shows no cluster.
func TestNoNodesNothingChanged(t *testing.T) {
	dirs := testDirs(t)
	cfg := config.Default(dirs)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	svc, err := runtime.New(context.Background(), runtime.Options{Config: cfg, Dirs: dirs, Version: "test", NoVault: true,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{}, errors.New("no browser here")
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close(context.Background())
	srv, err := ForAgent(agent.New(svc), Options{AgentToken: agentTok, OperatorToken: opTok})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()
	f := &fixture{t: t, srv: srv, ts: ts, logs: &syncBuffer{}}
	c := f.client("a")
	for _, body := range []string{`{"name":"x","node":"n1"}`, `{"name":"x","node_labels":{"a":"b"}}`} {
		r := f.do(req{method: "POST", path: "/v1/sessions", token: agentTok, client: c, body: body})
		if r.code() != string(tools.CodeInvalidParams) {
			t.Fatalf("%s without nodes: %d %s", body, r.status, r.body)
		}
	}
	r := f.do(req{method: "POST", path: "/v1/sessions", token: agentTok, client: c, body: `{"name":"x"}`})
	if r.code() == string(tools.CodeInvalidParams) || r.code() == string(cluster.CodeNoNodeAvailable) {
		t.Fatalf("a plain create: %d %s", r.status, r.body)
	}
	if h := f.do(req{method: "GET", path: "/health", token: opTok}); strings.Contains(h.body, "cluster") {
		t.Fatalf("health without nodes: %s", h.body)
	}
	if r := f.do(req{method: "GET", path: "/metrics", token: opTok}); strings.Contains(r.body, "reya_node_") {
		t.Fatal("node metrics without nodes")
	}
}
