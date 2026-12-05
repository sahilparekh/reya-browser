package page

import (
	"strings"
	"sync"
	"testing"

	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Refs of a document restored from the back/forward cache come back to
// life: the same nodes, the same refs.
func TestBackForwardCacheRevivesRefs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/nav.html")
	var mu sync.Mutex
	restored := false
	off := p.s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
		var fe page.EventFrameNavigated
		if unmarshal(ev.Params, &fe) == nil && fe.Frame != nil && fe.Frame.ParentID == "" && fe.Type == page.NavigationTypeBackForwardCacheRestore {
			mu.Lock()
			restored = true
			mu.Unlock()
		}
	})
	defer off()
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Next page"`)
	mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}}))
	// The old document's refs are not usable while it is away.
	r := p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}, Common: Common{TimeoutMS: 300}})
	if r.OK {
		t.Fatalf("a ref of the previous document worked on the next one")
	}
	if c := r.Error.Code; c != action.CodeStaleRef && c != action.CodeElementNotFound {
		t.Fatalf("ref of a document navigated away from: %s %s", c, r.Error.Message)
	}
	mustOK(t, p.Back(tctx(t), Common{}))
	mu.Lock()
	ok := restored
	mu.Unlock()
	if !ok {
		t.Skip("the browser did not restore the page from the back/forward cache")
	}
	r = mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}, Common: Common{Observe: "none"}}))
	if !strings.Contains(r.URL, "/act/next.html") {
		t.Fatalf("the revived ref did not follow the link: %s", r.URL)
	}
}
