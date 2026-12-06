package targets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// recorder collects the manager's events.
type recorder struct {
	mu      sync.Mutex
	events  []Event
	changed chan struct{}
}

func newRecorder() *recorder { return &recorder{changed: make(chan struct{})} }

func (r *recorder) emit(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *recorder) all(typ string) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Event
	for _, e := range r.events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// wait waits for an event of typ about id.
func (r *recorder) wait(t *testing.T, typ string, id target.ID) Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		r.mu.Lock()
		for _, e := range r.events {
			if e.Type == typ && e.TargetID == id {
				r.mu.Unlock()
				return e
			}
		}
		ch := r.changed
		r.mu.Unlock()
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("no %s event for %s", typ, id)
		}
	}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func start(t *testing.T, opts Options) (*Manager, *cdptest.Browser, *recorder) {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	rec := newRecorder()
	if opts.Emit == nil {
		opts.Emit = rec.emit
	}
	m := New(conn, opts)
	t.Cleanup(m.Close)
	return m, fake, rec
}

func attach(t *testing.T, fake *cdptest.Browser, parent, sid target.SessionID, id target.ID, typ string, extra map[string]any) {
	t.Helper()
	info := map[string]any{"targetId": id, "type": typ, "title": "", "url": "https://app.test/", "attached": true, "canAccessOpener": false}
	for k, v := range extra {
		info[k] = v
	}
	if err := fake.Emit(parent, "Target.attachedToTarget", map[string]any{
		"sessionId": sid, "targetInfo": info, "waitingForDebugger": true,
	}); err != nil {
		t.Fatal(err)
	}
}

// methodsOn returns the methods sent on session sid, in order.
func methodsOn(fake *cdptest.Browser, sid target.SessionID) []string {
	var out []string
	for _, r := range fake.Requests() {
		if r.SessionID == string(sid) {
			out = append(out, r.Method)
		}
	}
	return out
}

// coreSorted sorts the three calls the core hook sends together (after its
// first, Target.setAutoAttach), whose order is not defined.
func coreSorted(got []string) []string {
	got = slices.Clone(got)
	if len(got) >= 4 {
		slices.Sort(got[1:4])
	}
	return got
}

func waitReady(t *testing.T, m *Manager, id target.ID) *Target {
	t.Helper()
	ctx := ctxT(t)
	if _, err := m.WaitFor(ctx, func(i Info) bool { return i.TargetID == id && i.Attached }); err != nil {
		t.Fatalf("target %s never attached: %v", id, err)
	}
	tg := m.Target(id)
	select {
	case <-tg.Ready():
	case <-ctx.Done():
		t.Fatalf("target %s never became ready", id)
	}
	return tg
}

// waitCond waits until cond holds, re-checking whenever the registry changes.
func waitCond(t *testing.T, m *Manager, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		m.mu.Lock()
		ch := m.changed
		m.mu.Unlock()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatal("condition not met in time")
		}
	}
}

func TestStartEnablesDiscoveryAndFlatAutoAttach(t *testing.T) {
	m, fake, _ := start(t, Options{})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 || reqs[0].Method != "Target.setDiscoverTargets" || reqs[1].Method != "Target.setAutoAttach" {
		t.Fatalf("requests = %v", fake.Methods())
	}
	var p struct {
		AutoAttach             bool `json:"autoAttach"`
		WaitForDebuggerOnStart bool `json:"waitForDebuggerOnStart"`
		Flatten                bool `json:"flatten"`
	}
	if err := reqs[1].Decode(&p); err != nil || !p.AutoAttach || !p.WaitForDebuggerOnStart || !p.Flatten {
		t.Errorf("setAutoAttach params = %s", reqs[1].Params)
	}
	if err := m.Start(ctxT(t)); err != nil || len(fake.Requests()) != 2 {
		t.Errorf("second Start sent more: %v", fake.Methods())
	}
}

func TestPageInitPipelineOrder(t *testing.T) {
	m, fake, rec := start(t, Options{})
	var mu sync.Mutex
	var order []string
	hook := func(name string, prio int) Hook {
		return Hook{Name: name, Priority: prio, Run: func(ctx context.Context, tg *Target) error {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			return tg.Session().Call(ctx, "Test."+name, nil, nil)
		}}
	}
	m.AddHook(hook("tabs", PriorityTabs))
	m.AddHook(hook("network", PriorityNetwork))
	m.AddHook(hook("stealth", PriorityStealth))
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", map[string]any{"openerId": "T0"})
	tg := waitReady(t, m, "T1")
	if !tg.WaitingForDebugger() || tg.Type() != "page" {
		t.Errorf("target = %+v", tg)
	}
	want := []string{
		"Target.setAutoAttach", "Inspector.enable", "Page.enable", "Page.setLifecycleEventsEnabled",
		"Test.stealth", "Test.network", "Test.tabs", "Runtime.runIfWaitingForDebugger",
	}
	if got := coreSorted(methodsOn(fake, "S1")); !slices.Equal(got, want) {
		t.Errorf("session calls =\n %v\nwant\n %v", got, want)
	}
	ev := rec.wait(t, EventAttached, "T1")
	if ev.Data["opener"] != target.ID("T0") || ev.Data["type"] != "page" || ev.SessionID != "S1" {
		t.Errorf("attached event = %+v", ev)
	}
	if len(rec.all(EventInitFailed)) != 0 {
		t.Errorf("unexpected init failures: %+v", rec.all(EventInitFailed))
	}
}

func TestChildFrameAndWorkerHooks(t *testing.T) {
	m, fake, _ := start(t, Options{})
	var mu sync.Mutex
	ran := map[target.ID][]string{}
	m.AddHook(Hook{Name: "worker-only", Priority: PriorityNetwork, Types: []string{"worker"},
		Run: func(ctx context.Context, tg *Target) error {
			mu.Lock()
			ran[tg.ID()] = append(ran[tg.ID()], "worker-only")
			mu.Unlock()
			return nil
		}})
	m.AddHook(Hook{Name: "all", Priority: PriorityTabs, Types: []string{"*"},
		Run: func(ctx context.Context, tg *Target) error {
			mu.Lock()
			ran[tg.ID()] = append(ran[tg.ID()], "all")
			mu.Unlock()
			return nil
		}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "P", "TP", "page", nil)
	waitReady(t, m, "TP")
	attach(t, fake, "P", "F", "TF", "iframe", map[string]any{"parentFrameId": "TP"})
	attach(t, fake, "P", "W", "TW", "worker", nil)
	waitReady(t, m, "TF")
	waitReady(t, m, "TW")

	if i, _ := m.Get("TF"); i.ParentSession != "P" || i.ParentFrameID != "TP" || i.Type != "iframe" {
		t.Errorf("frame info = %+v", i)
	}
	if got := coreSorted(methodsOn(fake, "F")); !slices.Equal(got, []string{
		"Target.setAutoAttach", "Inspector.enable", "Page.enable", "Page.setLifecycleEventsEnabled", "Runtime.runIfWaitingForDebugger",
	}) {
		t.Errorf("frame calls = %v", got)
	}
	if got := methodsOn(fake, "W"); !slices.Equal(got, []string{"Runtime.runIfWaitingForDebugger"}) {
		t.Errorf("worker calls = %v (the core hook is for pages and frames only)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(ran["TW"], []string{"worker-only", "all"}) || !slices.Equal(ran["TF"], []string{"all"}) {
		t.Errorf("hooks ran = %v", ran)
	}
}

func TestFailingHookStillResumes(t *testing.T) {
	m, fake, rec := start(t, Options{})
	m.AddHook(Hook{Name: "broken", Priority: PriorityNetwork, Run: func(context.Context, *Target) error {
		return errors.New("boom")
	}})
	m.AddHook(Hook{Name: "panics", Priority: PriorityNetwork, Run: func(context.Context, *Target) error {
		panic("hook bug")
	}})
	later := make(chan struct{})
	m.AddHook(Hook{Name: "later", Priority: PriorityTabs, Run: func(context.Context, *Target) error {
		close(later)
		return nil
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	select {
	case <-later:
	default:
		t.Error("a hook after a failing one did not run")
	}
	got := methodsOn(fake, "S1")
	if got[len(got)-1] != "Runtime.runIfWaitingForDebugger" {
		t.Errorf("last call = %v", got)
	}
	fails := rec.all(EventInitFailed)
	if len(fails) != 2 || fails[0].Data["hook"] != "broken" || fails[1].Data["hook"] != "panics" ||
		!strings.Contains(fails[0].Data["error"].(string), "boom") {
		t.Errorf("init failures = %+v", fails)
	}
}

// A target paused at start whose preparation fails, or does not finish
// before the deadline, never runs: a page is closed, a frame or worker stays
// paused. Either way the outcome is reported. A later hook's failure, a
// target that was already running, and Close still resume as before.
func TestUnpreparedTargetIsWithheld(t *testing.T) {
	m, fake, rec := start(t, Options{InitTimeout: 300 * time.Millisecond})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	later := map[target.ID]bool{}
	var mu sync.Mutex
	m.AddHook(Hook{Name: "stealth", Priority: PriorityStealth, Types: []string{"*"}, Run: func(ctx context.Context, tg *Target) error {
		switch tg.ID() {
		case "TP", "TR":
			return errors.New("boom")
		case "TF":
			<-release // outlives the deadline, ignoring ctx on purpose
		}
		return nil
	}})
	m.AddHook(Hook{Name: "later", Priority: PriorityTabs, Types: []string{"*"}, Run: func(_ context.Context, tg *Target) error {
		mu.Lock()
		later[tg.ID()] = true
		mu.Unlock()
		return nil
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "SP", "TP", "page", nil)
	attach(t, fake, "SP", "SF", "TF", "iframe", nil)
	// Already running when it attached: there is nothing to withhold.
	if err := fake.Emit("", "Target.attachedToTarget", map[string]any{
		"sessionId": "SR", "waitingForDebugger": false,
		"targetInfo": map[string]any{"targetId": "TR", "type": "page", "title": "", "url": "https://app.test/", "attached": true},
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sid      target.SessionID
		id       target.ID
		withheld bool
		outcome  string
	}{{"SP", "TP", true, "closed"}, {"SF", "TF", true, "left paused"}, {"SR", "TR", false, ""}} {
		tg := waitReady(t, m, c.id)
		if tg.Withheld() != c.withheld {
			t.Errorf("%s: withheld = %v", c.id, tg.Withheld())
		}
		resumed := countOn(methodsOn(fake, c.sid), "Runtime.runIfWaitingForDebugger")
		if c.withheld && resumed != 0 || !c.withheld && resumed != 1 {
			t.Errorf("%s: resumed %d times: %v", c.id, resumed, methodsOn(fake, c.sid))
		}
		var held *Event
		for _, e := range rec.all(EventInitFailed) {
			if e.TargetID == c.id && e.Data["hook"] == HookWithheld {
				held = &e
			}
		}
		switch {
		case !c.withheld && held != nil:
			t.Errorf("%s: withheld event %+v for a target that ran", c.id, held.Data)
		case c.withheld && (held == nil || !strings.Contains(held.Data["error"].(string), c.outcome)):
			t.Errorf("%s: withheld event = %+v, want one saying %q", c.id, held, c.outcome)
		}
		mu.Lock()
		ran := later[c.id]
		mu.Unlock()
		if ran == c.withheld {
			t.Errorf("%s: the later hook ran = %v", c.id, ran)
		}
	}
	var closed []string
	for _, r := range fake.Requests() {
		if r.Method == "Target.closeTarget" {
			var p struct {
				TargetID string `json:"targetId"`
			}
			if err := r.Decode(&p); err != nil || r.SessionID != "" {
				t.Errorf("close request %+v: %v", r, err)
			}
			closed = append(closed, p.TargetID)
		}
	}
	if !slices.Equal(closed, []string{"TP"}) {
		t.Errorf("closed targets = %v, want only the page", closed)
	}
}

// Open reports a tab whose preparation failed as closed instead of loading
// the URL in it.
func TestOpenOfWithheldTab(t *testing.T) {
	m, fake, _ := start(t, Options{})
	m.AddHook(Hook{Name: "stealth", Priority: PriorityStealth, Run: func(context.Context, *Target) error {
		return errors.New("boom")
	}})
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		go func() {
			_ = fake.Emit("", "Target.attachedToTarget", map[string]any{"sessionId": "S1", "waitingForDebugger": true,
				"targetInfo": map[string]any{"targetId": "T1", "type": "page", "title": "", "url": "about:blank", "attached": true}})
		}()
		return map[string]any{"targetId": "T1"}, nil
	})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	_, err := m.Open(ctxT(t), "https://app.test/", OpenOptions{})
	if action.CodeOf(err) != CodeTabClosed {
		t.Fatalf("Open = %v, want %s", err, CodeTabClosed)
	}
	if n := fake.Count("Page.navigate"); n != 0 {
		t.Errorf("the withheld tab was navigated %d times", n)
	}
}

func TestHookPastTheDeadlineIsAbandoned(t *testing.T) {
	m, fake, rec := start(t, Options{InitTimeout: 200 * time.Millisecond})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	m.AddHook(Hook{Name: "stuck", Priority: PriorityNetwork, Run: func(ctx context.Context, _ *Target) error {
		<-release // ignores ctx on purpose
		return nil
	}})
	skipped := true
	m.AddHook(Hook{Name: "after", Priority: PriorityTabs, Run: func(context.Context, *Target) error {
		skipped = false
		return nil
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("resume took %s", d)
	}
	if !skipped {
		t.Error("a hook ran after the deadline passed")
	}
	if got := methodsOn(fake, "S1"); got[len(got)-1] != "Runtime.runIfWaitingForDebugger" {
		t.Errorf("calls = %v", got)
	}
	f := rec.wait(t, EventInitFailed, "T1")
	if f.Data["hook"] != "stuck" || !strings.Contains(f.Data["error"].(string), "deadline") {
		t.Errorf("init failure = %+v", f)
	}
}

func TestOnAttachSeesTheFirstEvents(t *testing.T) {
	got := make(chan string, 1)
	var m *Manager
	m, fake, _ := start(t, Options{OnAttach: func(tg *Target) {
		tg.Session().OnEvent("Page.frameNavigated", func(ev cdp.Event) {
			select {
			case got <- string(ev.Params):
			default:
			}
		})
	}})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	// Sent right after the attach, before the manager could react.
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "T1"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		if !strings.Contains(p, "T1") {
			t.Errorf("payload = %s", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first event of the new session was not delivered to the OnAttach handler")
	}
}

func TestCrashAndRecovery(t *testing.T) {
	m, fake, rec := start(t, Options{})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	if err := m.Check("T1"); err != nil {
		t.Fatalf("Check before crash: %v", err)
	}
	if err := fake.Emit("", "Target.targetCrashed", map[string]any{"targetId": "T1", "status": "crashed", "errorCode": 11}); err != nil {
		t.Fatal(err)
	}
	ev := rec.wait(t, EventCrashed, "T1")
	if ev.Data["status"] != "crashed" {
		t.Errorf("crash event = %+v", ev)
	}
	// The page session reports the same crash; it is not reported twice.
	if err := fake.Emit("S1", "Inspector.targetCrashed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Check("T1"); action.CodeOf(err) != CodeTabCrashed {
		t.Fatalf("Check after crash = %v", err)
	}
	// A sub-frame navigation does not clear it; a main-frame one does.
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "child", "parentId": "T1"}}); err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "T1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.WaitFor(ctxT(t), func(i Info) bool { return i.TargetID == "T1" && !i.Crashed }); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.all(EventCrashed)); n != 1 {
		t.Errorf("%d crash events, want 1", n)
	}
}

func TestDetachAndDestroy(t *testing.T) {
	m, fake, rec := start(t, Options{})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("", "Target.targetCreated", map[string]any{"targetInfo": map[string]any{
		"targetId": "T1", "type": "page", "title": "", "url": "about:blank", "attached": false, "canAccessOpener": false,
	}}); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	attach(t, fake, "S1", "W1", "TW", "worker", nil)
	waitReady(t, m, "TW")
	if err := fake.Emit("", "Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{
		"targetId": "T1", "type": "page", "title": "Hello", "url": "https://app.test/next", "attached": true, "canAccessOpener": false,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.WaitFor(ctxT(t), func(i Info) bool { return i.URL == "https://app.test/next" }); err != nil {
		t.Fatal(err)
	}
	if p := m.Pages(); len(p) != 1 || p[0].Title != "Hello" || p[0].SessionID != "S1" {
		t.Errorf("pages = %+v", p)
	}

	// The worker's session ends with its page's.
	if err := fake.Detach("", "S1"); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventDetached, "T1")
	if err := m.Check("T1"); action.CodeOf(err) != CodeTabClosed {
		t.Errorf("Check after detach = %v", err)
	}
	// Still discovered until destroyed.
	if _, ok := m.Get("T1"); !ok {
		t.Error("discovered page vanished on detach")
	}
	if err := fake.Emit("", "Target.targetDestroyed", map[string]any{"targetId": "T1"}); err != nil {
		t.Fatal(err)
	}
	waitCond(t, m, func() bool { _, ok := m.Get("T1"); return !ok })
	if m.Target("TW") != nil && m.Target("TW").Session().Err() == nil {
		t.Error("worker session still live after its page detached")
	}
}

func TestSessionGoneDuringInit(t *testing.T) {
	m, fake, rec := start(t, Options{})
	entered := make(chan struct{})
	m.AddHook(Hook{Name: "wait", Priority: PriorityNetwork, Run: func(ctx context.Context, tg *Target) error {
		close(entered)
		return tg.Session().Call(ctx, "Test.neverAnswered", nil, nil)
	}})
	fake.Handle("Test.neverAnswered", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	<-entered
	if err := fake.Detach("", "S1"); err != nil {
		t.Fatal(err)
	}
	tg := m.Target("T1")
	if tg != nil {
		select {
		case <-tg.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("init pipeline did not end after the session detached")
		}
	}
	rec.wait(t, EventDetached, "T1")
	if n := len(rec.all(EventInitFailed)); n != 0 {
		t.Errorf("a detached target was reported as an init failure: %+v", rec.all(EventInitFailed))
	}
}

func TestCloseStopsPipelines(t *testing.T) {
	m, fake, _ := start(t, Options{})
	m.AddHook(Hook{Name: "slow", Priority: PriorityNetwork, Run: func(ctx context.Context, tg *Target) error {
		return tg.Session().Call(ctx, "Test.neverAnswered", nil, nil)
	}})
	fake.Handle("Test.neverAnswered", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	if _, err := m.WaitFor(ctxT(t), func(i Info) bool { return i.Attached }); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { m.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung on a running pipeline")
	}
	if _, ok := m.Get("T1"); !ok {
		t.Error("registry not readable after Close")
	}
}

func TestOpenCreatesBlankThenNavigatesAfterInit(t *testing.T) {
	m, fake, _ := start(t, Options{})
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		var p struct {
			URL   string `json:"url"`
			Focus *bool  `json:"focus"`
		}
		if err := r.Decode(&p); err != nil || p.URL != "about:blank" || p.Focus == nil || *p.Focus {
			t.Errorf("createTarget params = %s", r.Params)
		}
		attach(t, fake, "", "S9", "T9", "page", map[string]any{"url": "about:blank"})
		return map[string]any{"targetId": "T9"}, nil
	})
	fake.Handle("Page.navigate", func(r cdptest.Request) (any, error) {
		return map[string]any{"frameId": "T9", "loaderId": "L1"}, nil
	})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctxT(t), "https://app.test/", OpenOptions{Background: true})
	if err != nil || tg.ID() != "T9" {
		t.Fatalf("Open = %v, %v", tg, err)
	}
	got := methodsOn(fake, "S9")
	resume := slices.Index(got, "Runtime.runIfWaitingForDebugger")
	nav := slices.Index(got, "Page.navigate")
	if resume < 0 || nav < resume {
		t.Errorf("methods on the new tab = %v; want the navigation after the resume", got)
	}
}

func TestOpenReportsNavigationErrors(t *testing.T) {
	m, fake, _ := start(t, Options{})
	fake.Handle("Target.createTarget", func(cdptest.Request) (any, error) {
		attach(t, fake, "", "S9", "T9", "page", nil)
		return map[string]any{"targetId": "T9"}, nil
	})
	fake.Respond("Page.navigate", map[string]any{"frameId": "T9", "errorText": "net::ERR_NAME_NOT_RESOLVED"})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	_, err := m.Open(ctxT(t), "https://nowhere.test/", OpenOptions{})
	var ae *action.Error
	if !errors.As(err, &ae) || ae.Code != CodeNavigationFailed || !strings.Contains(ae.Message, "ERR_NAME_NOT_RESOLVED") {
		t.Errorf("Open = %v", err)
	}
}

func TestCloseTurnsAutoAttachOff(t *testing.T) {
	m, fake, _ := start(t, Options{})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	m.Close()
	for _, sid := range []target.SessionID{"", "S1"} {
		var last struct {
			AutoAttach *bool `json:"autoAttach"`
		}
		found := false
		for _, r := range fake.Requests() {
			if r.SessionID == string(sid) && r.Method == "Target.setAutoAttach" {
				_ = r.Decode(&last)
				found = true
			}
		}
		if !found || last.AutoAttach == nil || *last.AutoAttach {
			t.Errorf("session %q: last setAutoAttach turned auto-attach on (or none was sent)", sid)
		}
	}
}

// A tab opened without access to its opener answers renderer calls only
// after it runs. Every hook's calls still go out before the resume, and
// Ready waits until the held replies arrived.
func TestHeldTargetSendsEveryHookBeforeResume(t *testing.T) {
	m, fake, rec := start(t, Options{})
	var mu sync.Mutex
	var held []cdptest.Request
	resumed := false
	hold := func(r cdptest.Request) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		if resumed {
			return nil, nil
		}
		held = append(held, r)
		return nil, cdptest.ErrNoReply
	}
	for _, method := range []string{"Page.enable", "Page.setLifecycleEventsEnabled", "Test.network", "Test.tabs"} {
		fake.Handle(method, hold)
	}
	fake.Handle("Runtime.runIfWaitingForDebugger", func(cdptest.Request) (any, error) {
		mu.Lock()
		resumed = true
		pending := held
		held = nil
		mu.Unlock()
		go func() {
			for _, r := range pending {
				_ = fake.Reply(r.ID, r.SessionID, map[string]any{})
			}
		}()
		return nil, nil
	})
	var finished []string
	hook := func(name string, prio int) Hook {
		return Hook{Name: name, Priority: prio, Run: func(ctx context.Context, tg *Target) error {
			err := tg.Session().Call(ctx, "Test."+name, nil, nil)
			mu.Lock()
			finished = append(finished, name)
			mu.Unlock()
			return err
		}}
	}
	m.AddHook(hook("tabs", PriorityTabs))
	m.AddHook(hook("network", PriorityNetwork))
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", map[string]any{"openerId": "T0", "openerFrameId": "F0", "canAccessOpener": false})
	tg := waitReady(t, m, "T1")
	if !tg.RepliesHeldUntilResumed() {
		t.Error("the tab is not recognized as held until resumed")
	}
	got := methodsOn(fake, "S1")
	resume := slices.Index(got, "Runtime.runIfWaitingForDebugger")
	for _, want := range []string{"Page.enable", "Page.setLifecycleEventsEnabled", "Test.network", "Test.tabs"} {
		if i := slices.Index(got, want); i < 0 || i > resume {
			t.Errorf("%s was not sent before the resume: %v", want, got)
		}
	}
	if slices.Index(got, "Test.network") > slices.Index(got, "Test.tabs") {
		t.Errorf("hooks sent out of priority order: %v", got)
	}
	mu.Lock()
	if len(finished) != 2 {
		t.Errorf("Ready before every hook finished: %v", finished)
	}
	mu.Unlock()
	if f := rec.all(EventInitFailed); len(f) != 0 {
		t.Errorf("init failures: %+v", f)
	}
	if i, _ := m.Get("T1"); i.OpenerID != "T0" || i.OpenerFrameID != "F0" || i.CanAccessOpener {
		t.Errorf("info = %+v", i)
	}
}

// A held target's hook runs concurrently with the pipeline, so it may have
// sent all its calls before the pipeline starts watching for them. Those
// calls still count as sent: the wait ends once they settle, not at the
// init deadline.
func TestHeldHookCallsSentBeforeTheWaitStillCount(t *testing.T) {
	m, fake, _ := start(t, Options{})
	fake.Handle("Test.held", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	tg := waitReady(t, m, "T1")

	audit := m.conn.Audit()
	since := auditHead(audit)
	callCtx, stopCall := context.WithCancel(context.Background())
	t.Cleanup(stopCall)
	go func() { _ = tg.Session().Call(callCtx, "Test.held", nil, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for lastSentOn(audit, "S1", since) == since {
		if time.Now().After(deadline) {
			t.Fatal("the call was never sent")
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begun := time.Now()
	err, finished := m.waitSentOrDone(ctx, tg, since, make(chan error))
	if err != nil || finished {
		t.Fatalf("waitSentOrDone = %v, finished %v after %s; want the call counted as sent", err, finished, time.Since(begun))
	}
}

// A popup that can reach its opener is not held: hooks run one after the
// other as usual.
func TestPopupWithOpenerIsNotHeld(t *testing.T) {
	m, fake, _ := start(t, Options{})
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", map[string]any{"openerId": "T0", "canAccessOpener": true})
	tg := waitReady(t, m, "T1")
	if tg.RepliesHeldUntilResumed() {
		t.Error("a popup with its opener was treated as held")
	}
	if i, _ := m.Get("T1"); !i.CanAccessOpener {
		t.Errorf("info = %+v", i)
	}
}

func TestOpenOptionsMapToCreateTarget(t *testing.T) {
	yes, no := true, false
	str := func(b *bool) string {
		if b == nil {
			return "unset"
		}
		return fmt.Sprint(*b)
	}
	for _, c := range []struct {
		o                         OpenOptions
		focus, background, window string
		bad                       bool
	}{
		{OpenOptions{}, "unset", "unset", "unset", false},
		{OpenOptions{Background: true}, "false", "unset", "unset", false},
		{OpenOptions{Focus: &no}, "false", "unset", "true", false},
		{OpenOptions{Focus: &yes}, "true", "unset", "unset", false},
		{OpenOptions{Inactive: true}, "unset", "true", "unset", false},
		{OpenOptions{Inactive: true, Focus: &no}, "false", "true", "unset", false},
		{OpenOptions{NewWindow: true}, "unset", "unset", "true", false},
		{OpenOptions{Background: true, Focus: &yes}, "", "", "", true},
		{OpenOptions{Inactive: true, Focus: &yes}, "", "", "", true},
	} {
		p, err := c.o.createParams()
		if c.bad {
			if action.CodeOf(err) != CodeInvalidArgs {
				t.Errorf("%+v: err = %v, want %s", c.o, err, CodeInvalidArgs)
			}
			continue
		}
		if err != nil || p.URL != "about:blank" || str(p.Focus) != c.focus || str(p.Background) != c.background || str(p.NewWindow) != c.window {
			t.Errorf("%+v: params focus=%s background=%s newWindow=%s url=%q err=%v", c.o, str(p.Focus), str(p.Background), str(p.NewWindow), p.URL, err)
		}
	}
}

func TestCallbacksRegisteredAfterNew(t *testing.T) {
	m, fake, _ := start(t, Options{})
	var mu sync.Mutex
	var attached []target.ID
	var events []string
	rmAttach := m.AddOnAttach(func(tg *Target) {
		mu.Lock()
		attached = append(attached, tg.ID())
		mu.Unlock()
	})
	rmEmit := m.AddEmit(func(e Event) {
		mu.Lock()
		events = append(events, e.Type+" "+string(e.TargetID))
		mu.Unlock()
	})
	panicky := m.AddOnAttach(func(*Target) { panic("callback bug") })
	defer panicky()
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	attach(t, fake, "", "S1", "T1", "page", nil)
	waitReady(t, m, "T1")
	rmAttach()
	rmEmit()
	attach(t, fake, "", "S2", "T2", "page", nil)
	waitReady(t, m, "T2")
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(attached, []target.ID{"T1"}) {
		t.Errorf("attach callbacks = %v", attached)
	}
	if !slices.Contains(events, EventAttached+" T1") || slices.Contains(events, EventAttached+" T2") {
		t.Errorf("events = %v", events)
	}
}
