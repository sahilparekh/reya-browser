package targets

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/cdp/cdptest"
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
		"Target.setAutoAttach", "Page.enable", "Page.setLifecycleEventsEnabled", "Inspector.enable",
		"Test.stealth", "Test.network", "Test.tabs", "Runtime.runIfWaitingForDebugger",
	}
	if got := methodsOn(fake, "S1"); !slices.Equal(got, want) {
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
	if got := methodsOn(fake, "F"); !slices.Equal(got, []string{
		"Target.setAutoAttach", "Page.enable", "Page.setLifecycleEventsEnabled", "Inspector.enable", "Runtime.runIfWaitingForDebugger",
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
	m.AddHook(Hook{Name: "broken", Priority: PriorityStealth, Run: func(context.Context, *Target) error {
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
