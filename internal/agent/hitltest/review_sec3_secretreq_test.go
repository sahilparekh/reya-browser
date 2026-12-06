package hitltest

import (
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// An answer that names no sites takes the requested site that is the page's own origin as the
// request was made. If the agent moves the session to another page between the listing and the
// answer, that answer is refused: the value is never stored for a site the person was not shown
// as the page's. An answer that names its sites still works.
func TestReviewSecretAnswerBoundToRequestPage(t *testing.T) {
	r := start10(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	agentCaller := session.Caller{Owner: r.owner}
	q, _, err := r.svc.RequestSecret(agentCaller, r.sessionID(), "SEC3_BOUND", "sign in", []string{"app.test", "idp.test"})
	if err != nil {
		t.Fatal(err)
	}
	if q.PageOrigin != "https://app.test" || !slices.Equal(q.OwnSites, []string{"app.test"}) {
		t.Fatalf("request: page %q, own sites %v", q.PageOrigin, q.OwnSites)
	}
	// The agent takes the session to the other requested site meanwhile.
	r.must("open", `{"url":"https://idp.test/r10/authorize"}`)
	var listed bool
	for _, l := range r.svc.SecretRequests() {
		if l.ID == q.ID {
			listed = true
			if l.PageOrigin != "https://app.test" || !slices.Equal(l.OwnSites, []string{"app.test"}) || !l.PageMoved || l.CurrentOrigin != "https://idp.test" {
				t.Errorf("listing: page %q own %v moved %v now %q", l.PageOrigin, l.OwnSites, l.PageMoved, l.CurrentOrigin)
			}
		}
	}
	if !listed {
		t.Fatal("the request is not listed")
	}
	_, _, err = r.svc.ProvideSecret(q.ID, []byte("Bound-Answer-Value-3391"), nil)
	if action.CodeOf(err) != vault.CodeScopeInvalid || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("an answer naming no sites after the page moved: %v, want %s", err, vault.CodeScopeInvalid)
	}
	// The request stays open, and an answer that names its sites is taken.
	got, _, err := r.svc.ProvideSecret(q.ID, []byte("Bound-Answer-Value-3391"), []string{"app.test"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Sites, []string{"app.test"}) {
		t.Errorf("stored for %v, want [app.test]", got.Sites)
	}
}
