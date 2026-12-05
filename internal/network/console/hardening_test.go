package console

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// plainTarget hides the debug methods of a session, like a target that
// cannot run debug mode.
type plainTarget struct{ s *cdp.Session }

func (p plainTarget) Call(ctx context.Context, m string, params, res any) error {
	return p.s.Call(ctx, m, params, res)
}
func (p plainTarget) OnEvent(m string, fn func(cdp.Event)) func() { return p.s.OnEvent(m, fn) }
func (p plainTarget) ID() target.SessionID                        { return p.s.ID() }
func (p plainTarget) TargetType() string                          { return p.s.TargetType() }
func (p plainTarget) Done() <-chan struct{}                       { return p.s.Done() }

func TestDefaultRedactorHidesURLParts(t *testing.T) {
	var r defaultRedactor
	for _, u := range []string{
		"https://bob:SECRETPW@app.test/x?access_token=SECRETTOKEN&page=2",
		"https://app.test/#/callback?id_token=SECRETTOKEN",
		"https://app.test/a#apiKey=SECRETTOKEN",
	} {
		if got, n := r.URL(u); strings.Contains(got, "SECRET") || n == 0 {
			t.Errorf("%q -> %q", u, got)
		}
	}
	if got, _ := r.URL("https://app.test/x?page=2&q=shoes"); got != "https://app.test/x?page=2&q=shoes" {
		t.Errorf("harmless query changed: %q", got)
	}
	got, _ := r.Text(`GET https://app.test/a?token=SECRETTOKEN 401 (see "https://u:SECRETPW@x.test/")`)
	if strings.Contains(got, "SECRET") || !strings.Contains(got, "GET https://app.test/a?token=") {
		t.Errorf("text: %q", got)
	}
}

// customRedactor stands in for the network package's rule-based redactor.
type customRedactor struct{ calls int }

func (c *customRedactor) URL(u string) (string, int) {
	c.calls++
	return strings.ReplaceAll(u, "keepme", "[gone]"), 1
}
func (c *customRedactor) Text(s string) (string, int) {
	c.calls++
	return strings.ReplaceAll(s, "keepme", "[gone]"), 1
}

func TestConfiguredRedactorIsUsedEverywhere(t *testing.T) {
	red := &customRedactor{}
	g := newRig(t, cdp.ModeStandard, Config{Redactor: red})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "network", "level": "error",
		"text": "load of https://app.test/keepme failed", "url": "https://app.test/?keepme",
		"stackTrace": map[string]any{"callFrames": []any{map[string]any{"functionName": "f", "url": "https://app.test/keepme.js"}}}}})
	g.emit("S1", "Audits.issueAdded", map[string]any{"issue": map[string]any{"code": "MixedContentIssue", "details": map[string]any{
		"mixedContentIssueDetails": map[string]any{"insecureURL": "http://x.test/", "request": map[string]any{"url": "http://x.test/keepme"}}}}})
	g.flush("S1")
	res, err := g.c.List(Query{Scope: "session"})
	if err != nil {
		t.Fatal(err)
	}
	out := Render(res, 0)
	for _, e := range res.Entries {
		out += e.URL + e.Text
		for _, f := range e.Stack {
			out += f.URL
		}
	}
	if strings.Contains(out, "keepme") || len(res.Entries) != 2 {
		t.Fatalf("redactor not applied (%d entries):\n%s", len(res.Entries), out)
	}
}

func TestDebugWithoutCapableTargetsIsNotDegraded(t *testing.T) {
	g := newRig(t, cdp.ModeOff, Config{})
	c := New(Config{})
	t.Cleanup(c.Close)
	if err := c.Attach(g.ctx, plainTarget{g.page}, "t1"); err != nil {
		t.Fatal(err)
	}
	notice, err := c.SetDebug(g.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if on, degraded := c.Status(); !on || degraded {
		t.Fatalf("on=%v degraded=%v", on, degraded)
	}
	if strings.HasPrefix(notice, "STEALTH_DEGRADED") {
		t.Fatalf("notice claims degradation: %q", notice)
	}
	// The first capable target attached then enables it, and only then is
	// the session degraded.
	s2, err := g.fake.Attach(g.ctx, g.conn, "", "S2", "page")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Attach(g.ctx, s2, "t2"); err != nil {
		t.Fatal(err)
	}
	if _, degraded := c.Status(); !degraded {
		t.Fatal("not degraded after a target enabled debug mode")
	}
}

func TestAttachRacesSetDebug(t *testing.T) {
	// Meaningful under -race; the end state must also be consistent.
	g := newRig(t, cdp.ModeOff, Config{})
	for i := 0; i < 20; i++ {
		s, err := g.fake.Attach(g.ctx, g.conn, "", target.SessionID(fmt.Sprintf("R%d", i)), "page")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = g.c.Attach(g.ctx, s, "t1") }()
		go func() { defer wg.Done(); _, _ = g.c.SetDebug(g.ctx, i%2 == 0) }()
		wg.Wait()
	}
	if _, err := g.c.SetDebug(g.ctx, false); err != nil {
		t.Fatal(err)
	}
	g.c.mu.Lock()
	targets := make([]*tgt, 0, len(g.c.targets))
	for _, x := range g.c.targets {
		targets = append(targets, x)
	}
	g.c.mu.Unlock()
	for _, x := range targets {
		x.dmu.Lock()
		on := x.debugOn
		x.dmu.Unlock()
		if on {
			t.Fatalf("target %s left in debug mode", x.t.ID())
		}
	}
}
