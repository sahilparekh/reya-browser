package network

import (
	"context"
	"sync"
	"testing"
)

// BeforeChange sees every request a mock or modify rule answers, and only those; refusing it
// fails the request instead of answering it with the rule's content.
func TestBeforeChangeSeesAndRefusesChanges(t *testing.T) {
	g := newRig(t, Config{})
	var mu sync.Mutex
	var seen []Change
	refuse := map[string]bool{"https://app.test/refused.js": true}
	router := NewRouter(RouterConfig{Recorder: g.rec, Bus: g.bus, Session: "s_test",
		BeforeChange: func(_ context.Context, c Change) bool {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, c)
			return !refuse[c.URL]
		}})
	t.Cleanup(router.Close)
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	rg := &routerRig{rig: g, router: router}
	for _, spec := range []RuleSpec{
		{URL: "**/blocked.js", Do: DoBlock},
		{URL: "**/mocked.js", Do: DoMock, Mock: &Mock{Body: "x()"}},
		{URL: "**/refused.js", Do: DoMock, Mock: &Mock{Body: "x()"}},
		{URL: "**/modified.js", Do: DoModify, Modify: &Modify{SetHeaders: map[string]string{"X-A": "1"}}},
	} {
		if _, err := router.AddRule(g.ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	for id, c := range map[string]struct{ url, want string }{
		"B": {"https://app.test/blocked.js", "Fetch.failRequest"},
		"M": {"https://app.test/mocked.js", "Fetch.fulfillRequest"},
		"R": {"https://app.test/refused.js", "Fetch.failRequest"},
		"D": {"https://app.test/modified.js", "Fetch.continueRequest"},
	} {
		rg.paused(id, c.url, "GET", "Script", nil)
		if a := rg.answer(id); a.Method != c.want {
			t.Errorf("%s: answered with %s, want %s", c.url, a.Method, c.want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	got := map[string]string{}
	for _, c := range seen {
		got[c.URL] = c.Do
		if c.Tab != "t1" || c.TargetID != g.page.TargetID() || c.ResourceType != "script" || c.Rule == "" {
			t.Errorf("change %+v", c)
		}
	}
	want := map[string]string{"https://app.test/mocked.js": DoMock, "https://app.test/refused.js": DoMock, "https://app.test/modified.js": DoModify}
	if len(got) != len(want) {
		t.Errorf("seen %v, want %v", got, want)
	}
	for u, d := range want {
		if got[u] != d {
			t.Errorf("seen %v, want %v", got, want)
		}
	}
}
