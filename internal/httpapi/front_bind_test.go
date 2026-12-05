package httpapi

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

func frontKeyFixture(t *testing.T, opt func(*Options)) (*fixture, string) {
	t.Helper()
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := apikey.Open(filepath.Join(dir, apikey.FileName))
	_, front, err := st.Create(apikey.Spec{Name: "front", Restrict: apikey.Restrictions{Front: true}})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.NodeInfo = func(k apikey.Key) cluster.NodeInfo {
			return cluster.NodeInfo{Instance: "i-1", Held: []cluster.HeldSession{}, Profiles: []string{}}
		}
		if opt != nil {
			opt(o)
		}
	})
	return f, front
}

// One front at a time may use a front key: a second front (another front id) is refused with
// FRONT_KEY_IN_USE while the first one uses it, and a malformed front id is refused.
func TestFrontKeyServesOneFront(t *testing.T) {
	f, front := frontKeyFixture(t, nil)
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	call := func(id string) resp {
		h := map[string]string{cluster.TenantHeader: "alpha"}
		if id != "" {
			h[cluster.FrontHeader] = id
		}
		return f.do(req{method: "POST", path: "/v1/clients", token: front, header: h})
	}
	if r := call(idA); r.status != 200 {
		t.Fatalf("first front: %d %s", r.status, r.body)
	}
	if r := call(idA); r.status != 200 {
		t.Fatalf("first front again: %d %s", r.status, r.body)
	}
	r := call(idB)
	if r.status != 409 || r.code() != string(cluster.CodeFrontKeyInUse) {
		t.Fatalf("second front on one key: %d %s", r.status, r.body)
	}
	if strings.Contains(r.body, idA) {
		t.Fatalf("the refusal names the other front: %s", r.body)
	}
	if r := call("not-an-id"); r.status != 403 {
		t.Fatalf("malformed front id: %d %s", r.status, r.body)
	}
}

// stubCluster is a front's router that has nothing on its nodes.
type stubCluster struct{}

func (stubCluster) Remote(session.Caller, string) bool  { return false }
func (stubCluster) Where(string) (string, string, bool) { return "", "", false }
func (stubCluster) Health() map[string]any              { return map[string]any{} }
func (stubCluster) WriteMetrics(io.Writer) error        { return nil }
func (stubCluster) EndTenant(string)                    {}
func (stubCluster) Routed() []cluster.RoutedSession     { return nil }
func (stubCluster) WithPlacement(ctx context.Context, _ string, _ map[string]string) context.Context {
	return ctx
}
func (stubCluster) Stream(context.Context, session.Caller, string, cluster.StreamQuery, func() bool, io.Writer,
	func() error) (string, *tools.Result) {
	return "", nil
}

// A front is not a node of another front: its tenant header is refused with a typed error.
func TestChainedFrontRefused(t *testing.T) {
	f, front := frontKeyFixture(t, func(o *Options) { o.Cluster = stubCluster{} })
	r := f.do(req{method: "POST", path: "/v1/clients", token: front, header: map[string]string{cluster.TenantHeader: "alpha"}})
	if r.status != 409 || r.code() != string(cluster.CodeFrontKeyInUse) {
		t.Fatalf("a front used as a node: %d %s", r.status, r.body)
	}
}
