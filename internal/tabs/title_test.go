package tabs

import (
	"testing"
	"time"
)

// A tab's address comes from its page's own events and its title from the browser's, so the
// two are not always of the same page. A title is listed with the address the browser told
// it with, and the title of a page the tab has left is not listed as the next page's.
func TestTitleIsListedWithThePageItWasToldFor(t *testing.T) {
	env := startFake(t, nil)
	tab := env.page("P1", map[string]any{"url": "https://app.test/result?k=1", "title": "app.test/result?k=1"})
	info := func() TabInfo {
		t.Helper()
		i, err := env.tr.Tab(tab)
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	told := func(title, u string) {
		t.Helper()
		if err := env.fake.Emit("", "Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{
			"targetId": "P1", "type": "page", "title": title, "url": u, "attached": true, "canAccessOpener": false}}); err != nil {
			t.Fatal(err)
		}
	}
	if i := info(); i.Title != "app.test/result?k=1" || i.TitleAt != "https://app.test/result?k=1" {
		t.Fatalf("the first title: %+v", i)
	}

	// The page's own event is ahead: the tab shows the next page, whose title is not told yet.
	// The title it has is the last page's, and is not listed.
	env.navigate("P1", "https://evil.test/partner")
	if i := info(); i.Title != "" || i.TitleAt != "" {
		t.Errorf("the title of the page the tab left is listed for the next one: %+v", i)
	}
	told("Partner", "https://evil.test/partner")
	env.waitFor("the next page's title", func() bool { return info().Title == "Partner" })
	if i := info(); i.TitleAt != "https://evil.test/partner" {
		t.Errorf("the title is listed with %q", i.TitleAt)
	}

	// The browser's telling is ahead: the title is the next page's while the address is the
	// last one's still. It is listed with the address it was told with.
	told("Third page", "https://third.test/c")
	env.waitFor("a title told ahead of its page", func() bool { return info().Title == "Third page" })
	if i := info(); i.URL != "https://evil.test/partner" || i.TitleAt != "https://third.test/c" {
		t.Errorf("a title told ahead of its page: %+v", i)
	}
	env.navigate("P1", "https://third.test/c")
	if i := info(); i.Title != "Third page" || i.TitleAt != "https://third.test/c" {
		t.Errorf("the title told ahead was dropped when its page arrived: %+v", i)
	}

	// A change of address within the page keeps its title.
	env.emitOn("P1", "Page.navigatedWithinDocument", map[string]any{"frameId": "P1", "url": "https://third.test/c#part"})
	env.waitFor("the address within the page", func() bool { return info().URL == "https://third.test/c#part" })
	if i := info(); i.Title != "Third page" {
		t.Errorf("a move within the page dropped its title: %+v", i)
	}

	// The page is loaded again: the title was told for this address, and stays.
	env.emitOn("P1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "P1", "loaderId": "L-again", "url": "https://third.test/c",
		"domainAndRegistry": "", "securityOrigin": originOf("https://third.test/c"), "mimeType": "text/html", "secureContextType": "Secure",
		"crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []any{}}, "type": "Navigation"})
	env.waitFor("the page loaded again", func() bool { return info().URL == "https://third.test/c" })
	if i := info(); i.Title != "Third page" {
		t.Errorf("loading the page again dropped its title: %+v", i)
	}
}

// The tab layer has texts masked while it holds its own lock (a dialog's message, a notice),
// and the masking asks which page a tab shows. That question never waits for the lock: asked
// while the lock is held, by the tracker's own call or another, it is told so at once and
// the asker goes by what it knows itself. A waiting question there stopped the whole tab
// layer for good.
func TestTargetIfFreeNeverWaitsForTheLock(t *testing.T) {
	tr := &Tracker{}
	done := make(chan bool, 1)
	tr.locked(func() {
		go func() {
			_, free := tr.TargetIfFree("t1")
			done <- free
		}()
		select {
		case free := <-done:
			if free {
				t.Error("the lock was reported free while it was held")
			}
		case <-time.After(5 * time.Second):
			t.Error("the question waited for the lock")
		}
	})
	if tg, free := tr.TargetIfFree("t1"); !free || tg != nil {
		t.Errorf("with the lock free and no such tab: target %v, free %v", tg, free)
	}
}
