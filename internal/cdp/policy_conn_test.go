package cdp_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// noticeLog collects notices. They arrive asynchronously, so tests wait for
// the count they expect.
type noticeLog struct {
	mu      sync.Mutex
	ns      []cdp.Notice
	changed chan struct{}
}

func newNoticeLog() *noticeLog { return &noticeLog{changed: make(chan struct{})} }

func (l *noticeLog) add(n cdp.Notice) {
	l.mu.Lock()
	l.ns = append(l.ns, n)
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

func (l *noticeLog) ofType(typ string) []cdp.Notice {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []cdp.Notice
	for _, n := range l.ns {
		if n.Type == typ {
			out = append(out, n)
		}
	}
	return out
}

// wait waits until at least n notices of typ have arrived and returns them.
func (l *noticeLog) wait(t *testing.T, typ string, n int) []cdp.Notice {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		l.mu.Lock()
		ch := l.changed
		l.mu.Unlock()
		if got := l.ofType(typ); len(got) >= n {
			return got
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatalf("waited for %d %s notices, got %d", n, typ, len(l.ofType(typ)))
		}
	}
}

// policyConn starts a connection whose transport is wrapped in a
// RecordingTransport, so tests can prove what reached the wire.
func policyConn(t *testing.T, mode cdp.Mode) (*cdp.Conn, *cdptest.Browser, *cdp.RecordingTransport, *noticeLog) {
	t.Helper()
	fake := cdptest.New(cdptest.Options{})
	rec := cdp.NewRecordingTransport(fake.Transport(), cdp.RecordingOptions{})
	notes := newNoticeLog()
	conn := cdp.NewConn(rec, cdp.Options{Policy: cdp.NewPolicy(mode), OnNotice: notes.add})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	return conn, fake, rec, notes
}

// A refused call writes nothing, returns CDP_POLICY_DENIED, is audited as
// denied and reported as a notice.
func TestPolicyThroughConnDenies(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, rec, notes := policyConn(t, cdp.ModeStandard)
	ctx := testCtx(t)
	page := attach(t, conn, fake, "", "P", "page")

	banned := []struct {
		method string
		params any
	}{
		{"Runtime.enable", nil},
		{"Console.enable", nil},
		{"Debugger.enable", nil},
		{"Page.setBypassCSP", map[string]bool{"enabled": true}},
		{"Runtime.addBinding", map[string]string{"name": "x"}},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": "1"}},
		{"Runtime.evaluate", map[string]string{"expression": "1"}},
		{"Runtime.evaluate", map[string]any{"expression": "1\n//# sourceURL=x", "contextId": 3}},
	}
	for _, b := range banned {
		err := page.Call(ctx, b.method, b.params, nil)
		if !errors.Is(err, cdp.ErrPolicyDenied) || action.CodeOf(err) != cdp.CodePolicyDenied {
			t.Fatalf("%s: got %v, want CDP_POLICY_DENIED", b.method, err)
		}
	}
	// Prove nothing was written: a later allowed call is the first frame.
	if err := page.Call(ctx, "Page.enable", nil, nil); err != nil {
		t.Fatal(err)
	}
	if frames := rec.Frames(); len(frames) != 1 || frames[0].Method != "Page.enable" {
		t.Fatalf("frames on the wire: %+v", frames)
	}
	if m := fake.Methods(); len(m) != 1 || m[0] != "Page.enable" {
		t.Fatalf("the fake browser received %v", m)
	}

	audit := conn.Audit()
	if got := audit.Count("Runtime.enable", cdp.VerdictDenied); got != 1 {
		t.Fatalf("audit: Runtime.enable denied %d times", got)
	}
	if got := audit.Sent("Runtime.enable"); got != 0 {
		t.Fatalf("audit: Runtime.enable sent %d times", got)
	}
	if got := audit.Sent("Page.enable"); got != 1 {
		t.Fatalf("audit: Page.enable sent %d times", got)
	}
	pd := notes.wait(t, cdp.NoticePolicyDenied, len(banned))
	if len(pd) != len(banned) {
		t.Fatalf("%d policy_denied notices, want %d", len(pd), len(banned))
	}
	if n := pd[0]; n.SessionID != "P" || n.Data["method"] != "Runtime.enable" || n.Data["sent"] != false {
		t.Fatalf("notice: %+v", n)
	}
}

// Test 01-POL-05 (audit half): a granted main-world call is sent, audited
// with the grant and its reason, and reported as detectable; strict mode
// refuses it and writes nothing.
func TestPolicyThroughConnGrants(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, rec, notes := policyConn(t, cdp.ModeStandard)
	page := attach(t, conn, fake, "", "P", "page")
	ctx := cdp.WithGrant(testCtx(t), cdp.GrantMainWorld, "eval tool, world=main")

	if err := page.Call(ctx, "Runtime.evaluate", map[string]string{"expression": "window.x"}, nil); err != nil {
		t.Fatal(err)
	}
	if rec.Count("Runtime.evaluate") != 1 {
		t.Fatal("granted call was not written")
	}
	var found bool
	for _, e := range conn.Audit().Entries() {
		if e.Method == "Runtime.evaluate" {
			found = true
			if e.Verdict != cdp.VerdictGranted || e.Grant != cdp.GrantMainWorld || e.GrantReason != "eval tool, world=main" || e.SessionID != "P" || e.TargetType != "page" {
				t.Fatalf("audit entry: %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("granted call not audited")
	}
	if d := notes.wait(t, cdp.NoticeDetectable, 1); len(d) != 1 || d[0].Data["grant_reason"] != "eval tool, world=main" {
		t.Fatalf("detectable notices: %+v", d)
	}

	conn.Policy().SetMode(cdp.ModeStrict)
	err := page.Call(ctx, "Runtime.evaluate", map[string]string{"expression": "window.x"}, nil)
	if action.CodeOf(err) != cdp.CodeMainWorldRefused {
		t.Fatalf("strict: got %v, want STEALTH_MAIN_WORLD_REFUSED", err)
	}
	if rec.Count("Runtime.evaluate") != 1 {
		t.Fatal("strict mode wrote a main-world call")
	}
}

// ModeOff sends what the other modes refuse, and says so.
func TestPolicyOffSendsWithWarning(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake, rec, notes := policyConn(t, cdp.ModeOff)
	page := attach(t, conn, fake, "", "P", "page")
	if err := page.Call(testCtx(t), "Runtime.enable", nil, nil); err != nil {
		t.Fatal(err)
	}
	if rec.Count("Runtime.enable") != 1 || fake.Count("Runtime.enable") != 1 {
		t.Fatal("Runtime.enable was not sent in off mode")
	}
	if conn.Audit().Count("Runtime.enable", cdp.VerdictWarned) != 1 {
		t.Fatalf("audit: %+v", conn.Audit().Counts())
	}
	pd := notes.wait(t, cdp.NoticePolicyDenied, 1)
	if len(pd) != 1 || pd[0].Data["sent"] != true || pd[0].Data["mode"] != "off" {
		t.Fatalf("policy_denied notices: %+v", pd)
	}
	if len(notes.wait(t, cdp.NoticeDetectable, 1)) != 1 {
		t.Fatal("no detectable notice in off mode")
	}
}

func TestRecordingTransportBounds(t *testing.T) {
	cdp.CheckNoLeaks(t)
	fake := cdptest.New(cdptest.Options{})
	rec := cdp.NewRecordingTransport(fake.Transport(), cdp.RecordingOptions{MaxFrames: 3, MaxParamBytes: 32})
	conn := cdp.NewConn(rec, cdp.Options{})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	ctx := context.Background()
	for _, m := range []string{"A.one", "A.two", "A.three", "A.four"} {
		if err := conn.Browser().Call(ctx, m, map[string]string{"k": "v"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Browser().Call(ctx, "A.big", map[string]string{"k": "0123456789012345678901234567890123456789"}, nil); err != nil {
		t.Fatal(err)
	}
	f := rec.Frames()
	if len(f) != 3 || f[0].Method != "A.three" || f[1].Method != "A.four" || f[2].Method != "A.big" {
		t.Fatalf("frames: %+v", f)
	}
	if string(f[0].Params) != `{"k":"v"}` || f[0].ID == 0 {
		t.Fatalf("frame params: %+v", f[0])
	}
	if !f[2].Truncated || f[2].Params != nil {
		t.Fatalf("oversized params kept: %+v", f[2])
	}
	if rec.Count("A.one") != 1 || rec.Methods()["A.big"] != 1 {
		t.Fatal("totals lost frames that left the ring")
	}
}
