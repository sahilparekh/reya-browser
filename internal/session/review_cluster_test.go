package session

import (
	"strings"
	"testing"
)

// A front key's labels share its session bound (Limits.Group). When one label is refused at
// that bound, the error must not count the sessions of the key's other labels (other front
// tenants): label b, which holds none, must not learn that other tenants run 2.
func TestReviewClusterGroupLimitHidesOtherLabels(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Max = 8 })
	const fk = "ffffffffffffffff"
	group := fk + "/"
	a, _ := keyCaller("api:"+fk+":front-a:1:1", fk+"/a", &Limits{MaxSessions: 2, Group: group})
	b, _ := keyCaller("api:"+fk+":front-b:1:2", fk+"/b", &Limits{MaxSessions: 2, Group: group})
	h.create(t, a, Config{Name: "a1"})
	h.create(t, a, Config{Name: "a2"})
	_, _, err := h.m.Create(ctxT(t), b, Config{Name: "b1"})
	wantCode(t, err, CodeLimit)
	if strings.Contains(err.Error(), "2 are open") {
		t.Fatalf("a tenant with no session is told how many sessions other tenants of the front run: %v", err)
	}
}
