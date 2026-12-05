package console

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Independent review tests: each pins a property found broken or missing in
// review, or one that already held.

func TestReviewConsoleURLsKeepQueryTokens(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "network", "level": "error",
		"text": "Failed to load resource: the server responded with a status of 401 ()",
		"url":  "https://bob:SECRETPW@app.test/api?access_token=SECRETTOKEN&x=1"}})
	g.emit("S1", "Audits.issueAdded", map[string]any{"issue": map[string]any{"code": "CorsIssue", "details": map[string]any{
		"corsIssueDetails": map[string]any{"request": map[string]any{"url": "https://api.test/x?token=SECRETTOKEN"}}}}})
	g.flush("S1")
	res, err := g.c.List(Query{Scope: "session"})
	if err != nil {
		t.Fatal(err)
	}
	out := Render(res, 0)
	for _, e := range res.Entries {
		out += e.URL
	}
	for _, s := range []string{"SECRETTOKEN", "SECRETPW"} {
		if strings.Contains(out, s) {
			t.Errorf("console output leaks %s:\n%s", s, out)
		}
	}
}

func TestReviewConsoleAttachRacesClose(t *testing.T) {
	// Meaningful under -race.
	g := newRig(t, cdp.ModeStandard, Config{})
	for i := 0; i < 40; i++ {
		c := New(Config{})
		s, err := g.fake.Attach(g.ctx, g.conn, "", target.SessionID(fmt.Sprintf("X%d", i)), "page")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = c.Attach(g.ctx, s, "t1") }()
		go func() { defer wg.Done(); c.Close() }()
		wg.Wait()
		c.Close()
	}
}

func TestReviewRenderMaskSkipsStackFrames(t *testing.T) {
	m := &lateMasker{}
	g := newRig(t, cdp.ModeStandard, Config{Masker: m})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": "x",
		"stackTrace": map[string]any{"callFrames": []map[string]any{{"functionName": "f", "url": "https://app.test/a.js?LATESECRET", "lineNumber": 1, "columnNumber": 2}}}}})
	g.flush("S1")
	m.set("LATESECRET")
	res, _ := g.c.List(Query{Scope: "session"})
	if u := res.Entries[0].Stack[0].URL; strings.Contains(u, "LATESECRET") {
		t.Errorf("stack frame URL not masked at render: %s", u)
	}
}

// ---------------------------------------------------------------- properties that hold

func TestReviewMaskerOnEveryPathAndInvalidUTF8(t *testing.T) {
	m := &lateMasker{}
	g := newRig(t, cdp.ModeStandard, Config{Masker: m, MaxTextBytes: 64})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error",
		"text": "boom LATESECRET " + strings.Repeat("é", 100), "url": "https://app.test/?q=LATESECRET",
	}})
	// Raw invalid UTF-8 straight off the wire is tolerated.
	raw := "{\"method\":\"Log.entryAdded\",\"sessionId\":\"S1\",\"params\":{\"entry\":{\"source\":\"other\",\"level\":\"error\",\"text\":\"bad \xff\xfe LATESECRET\"}}}"
	if err := g.fake.SendRaw([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	g.flush("S1")
	m.set("LATESECRET")
	res, err := g.c.List(Query{Scope: "session"})
	if err != nil {
		t.Fatal(err)
	}
	line, _ := g.c.Notice(0)
	all := Render(res, 0) + line
	for _, e := range res.Entries {
		all += e.Text + e.URL
	}
	if strings.Contains(all, "LATESECRET") {
		t.Fatalf("secret leaked: %s", all)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("entries %d", len(res.Entries))
	}
	if !res.Entries[0].Truncated {
		t.Fatalf("text cap: %d", len(res.Entries[0].Text))
	}
}

type lateMasker struct {
	mu     sync.Mutex
	secret string
}

func (m *lateMasker) set(s string) { m.mu.Lock(); m.secret = s; m.mu.Unlock() }
func (m *lateMasker) MaskString(s string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.secret == "" {
		return s
	}
	return strings.ReplaceAll(s, m.secret, "[secret:LATE]")
}

func TestReviewDebugOnlyThroughSessionAndNeverInStealth(t *testing.T) {
	for _, mode := range []cdp.Mode{cdp.ModeStandard, cdp.ModeStrict} {
		g := newRig(t, mode, Config{})
		if _, err := g.c.SetDebug(g.ctx, true); action.CodeOf(err) != cdp.CodePolicyDenied {
			t.Fatalf("%v: debug allowed: %v", mode, err)
		}
		if on, degraded := g.c.Status(); on || degraded {
			t.Fatalf("%v: state changed on refusal", mode)
		}
		for _, m := range g.fake.Methods() {
			if strings.HasPrefix(m, "Runtime.") || strings.HasPrefix(m, "Debugger.") || strings.HasPrefix(m, "Console.") {
				t.Fatalf("%v: sent %s", mode, m)
			}
		}
	}
}

func TestReviewCloseReleasesWait(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{})
	done := make(chan struct{})
	go func() {
		_, _ = g.c.Wait(g.ctx, Query{Scope: "session", After: "n0", Level: "error"})
		close(done)
	}()
	g.c.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait outlived Close")
	}
	// Late events after Close are ignored and do not panic on the closed channel.
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": "late"}})
}

func TestReviewRetentionNeverExceedsCap(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{MaxEntries: 10})
	for i := 0; i < 3000; i++ {
		g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": "x"}})
	}
	g.flush("S1")
	g.c.mu.Lock()
	live, backing := len(g.c.entries)-g.c.head, len(g.c.entries)
	g.c.mu.Unlock()
	if live != 10 || backing > 2048+10 {
		t.Fatalf("live %d backing %d", live, backing)
	}
}
