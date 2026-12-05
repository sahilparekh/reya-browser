package page

import (
	"net/http"
	"testing"
	"time"
)

// A page of nested blocks around one large text: every block's text content is the whole text.
const locateHeavyPage = `<!doctype html><meta charset="utf-8"><title>Heavy</title><body><script>
let d = document.body;
for (let i = 0; i < 400; i++) { const n = document.createElement('div'); d.appendChild(n); d = n; }
d.id = 'inner';
d.textContent = 'a '.repeat(500000);
</script>`

// The locator bundle normalises the whole text content of the element, and then of every element
// with the same tag (up to 500), before cutting each to 80 characters. On a page whose blocks
// nest around a large text that is hundreds of megabytes of string work on the page's main
// thread. locateTimeout (300 ms) only stops waiting for the answer: the script keeps the renderer
// busy, and the click that follows waits behind it, so the action is seconds slower with the
// action log's locators on (the default) than without, and the page sees one long task.
func TestReviewLocatorBundleBlocksPage(t *testing.T) {
	e := newEnv(t)
	e.handle("app.test", "/heavy", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(locateHeavyPage))
	})
	p := e.open(t, site+"/heavy")
	click := func(withSink bool) time.Duration {
		ctx := tctx(t)
		if withSink {
			ctx = WithTargetSink(ctx, func(ResolvedTarget) {})
		}
		start := time.Now()
		mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#inner"}, Common: Common{Observe: "none"}}))
		return time.Since(start)
	}
	click(false) // warm up
	without := click(false)
	with := click(true)
	t.Logf("click: %v without a locator bundle, %v with one", without, with)
	if with-without > time.Second {
		t.Errorf("the locator bundle made one click %v slower (its own bound is %v)", with-without, locateTimeout)
	}
}
