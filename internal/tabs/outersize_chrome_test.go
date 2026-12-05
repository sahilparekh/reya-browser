package tabs_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// outerProbe is a page whose first inline script records the window's outer size as the page
// first sees it, before anything else runs.
const outerProbe = `<!doctype html><html><head><script>document.documentElement.dataset.outer = outerWidth + 'x' + outerHeight</script>
<title>outer</title></head><body><a id=blank target=_blank href="/outer/probe.html?via=blank">blank</a></body></html>`

func outerSetup(s *testsite.Site) {
	s.HandleFunc("app.test", "/outer/probe.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprint(w, outerProbe)
	})
}

// outerOf returns the outer size the probe page in tab recorded, waiting for it to load.
func (env *browserEnv) outerOf(tab string) string {
	env.t.Helper()
	tg, err := env.tr.Target(tab)
	if err != nil {
		env.t.Fatal(err)
	}
	var got string
	err = env.reg.CallValue(env.ctx(20*time.Second), tg.Session(), "", `function() {
		return new Promise((resolve) => {
			const check = () => { const v = document.documentElement && document.documentElement.dataset.outer; if (v) { resolve(v); return true; } return false; };
			if (check()) return;
			const t = setInterval(() => { if (check()) clearInterval(t); }, 20);
		});
	}`, nil, &got)
	if err != nil {
		env.t.Fatalf("reading the outer size on %s: %v", tab, err)
	}
	return got
}

func zeroOuter(v string) bool {
	var w, h int
	if _, err := fmt.Sscanf(v, "%dx%d", &w, &h); err != nil {
		return true
	}
	return w == 0 || h == 0
}

// TestChromeNewTabOuterSizeNeverZero: a page opened in a new tab sees a real outer window size
// from its first inline script on. Without RenderDocument turned off, Chrome sometimes commits
// the page before the window geometry arrives and the script reads 0x0. A cross-site
// window.open popup can still read 0 now and then (the process swap on commit keeps the race),
// so only tabs we open, same-site popups and target=_blank links are checked. The tracker runs
// with Headless set, as sessions do: a headless tab created without focus stays hidden and
// reads 0x0 for good.
func TestChromeNewTabOuterSizeNeverZero(t *testing.T) {
	env := startBrowser(t, outerSetup, func(o *tabs.Options) { o.Headless = true })
	const opens = 30
	for i := range opens {
		info, err := env.tr.Open(env.ctx(30*time.Second), fmt.Sprintf("https://app.test/outer/probe.html?n=%d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		if v := env.outerOf(info.ID); zeroOuter(v) {
			t.Fatalf("open %d: the first script read outer size %q", i, v)
		}
		if err := env.tr.CloseTab(env.ctx(10*time.Second), info.ID, false); err != nil {
			t.Fatal(err)
		}
	}

	opener := env.goTo("https://app.test/outer/probe.html?opener=1")
	seen := map[string]bool{opener: true}
	newTab := func() string {
		n := env.waitNotice(tabs.EventTabOpened, func(n tabs.Notice) bool { return !seen[n.Tab] })
		seen[n.Tab] = true
		return n.Tab
	}
	closeTab := func(id string) {
		if err := env.tr.CloseTab(env.ctx(10*time.Second), id, false); err != nil {
			t.Fatal(err)
		}
		if err := env.tr.Switch(env.ctx(10*time.Second), opener); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		mk := env.tr.BeginAction(opener)
		env.run(opener, `function(i){ setTimeout(() => window.open('/outer/probe.html?popup=' + i), 0) }`, i)
		env.tr.Settle(env.ctx(20*time.Second), mk)
		id := newTab()
		if v := env.outerOf(id); zeroOuter(v) {
			t.Fatalf("same-site window.open %d: the first script read outer size %q", i, v)
		}
		closeTab(id)

		env.click(opener, "#blank")
		id = newTab()
		if v := env.outerOf(id); zeroOuter(v) {
			t.Fatalf("target=_blank %d: the first script read outer size %q", i, v)
		}
		closeTab(id)
	}
}
