package httpapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// A front key's clients and event streams on a node are shared per label, with a reserve
// for the front's own machine. One front tenant (one API key of the front, with many
// clients) must not exhaust the quota for every other tenant of the front.
func TestReviewClusterOneLabelCannotExhaustFrontKeyClients(t *testing.T) {
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := apikey.Open(filepath.Join(dir, apikey.FileName))
	_, front, err := st.Create(apikey.Spec{Name: "front", Restrict: apikey.Restrictions{Front: true, MaxClients: 2}})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(o *Options) { o.Keys = st })
	hdr := func(v string) map[string]string { return map[string]string{cluster.TenantHeader: v} }
	for range 2 {
		if r := f.do(req{method: "POST", path: "/v1/clients", token: front, header: hdr("hostile")}); r.status != 200 {
			t.Fatalf("client for label hostile: %d %s", r.status, r.body)
		}
	}
	if r := f.do(req{method: "POST", path: "/v1/clients", token: front, header: hdr("local")}); r.status != 200 {
		t.Fatalf("another front tenant (the front's own machine) is refused a client because one tenant used the key's quota: %d %s",
			r.status, r.body)
	}
}

// Revoking an API key on a front must close its sessions on every node too, including a
// session the key released, which would otherwise stay open there out of everyone's reach.
func TestReviewClusterRevokedFrontKeyClosesNodeSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("real browser")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	n1 := startClusterNode(t, "node-1", site)
	f := startClusterFront(t, n1)
	k, keyA, err := f.keys.Create(apikey.Spec{Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	ca := f.newClient(keyA, "a")
	if st, env, body := f.do(context.Background(), "POST", "/v1/sessions", keyA, ca, `{"name":"kept"}`); st != 200 || !env.OK {
		t.Fatalf("create: %d %s", st, body)
	}
	f.mustCall(keyA, ca, "session", map[string]any{"action": "release", "name": "kept"})
	onNode := func() int {
		n := 0
		for _, i := range n1.svc.Manager().List(operatorCaller).Sessions {
			if strings.HasPrefix(i.Key, cluster.NodeTenant(n1.keyID, k.ID)) {
				n++
			}
		}
		return n
	}
	if onNode() != 1 {
		t.Fatal("the session is not on the node")
	}
	if _, err := f.keys.Revoke(k.ID); err != nil {
		t.Fatal(err)
	}
	st, _, _ := f.do(context.Background(), "POST", "/v1/snapshot", keyA, ca, `{}`)
	if st != 401 {
		t.Fatalf("revoked key: %d", st)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && onNode() > 0 {
		time.Sleep(200 * time.Millisecond)
	}
	if n := onNode(); n > 0 {
		b, _ := json.Marshal(n1.svc.Manager().List(operatorCaller).Sessions)
		t.Fatalf("%d session(s) of the revoked key stay open on the node: %s", n, b)
	}
}
