package worlds

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// fakeWorlds answers world creation with increasing context ids and handles
// "H<ctx>".
type fakeWorlds struct {
	fake    *cdptest.Browser
	nextCtx atomic.Int64
}

func setup(t *testing.T, mode cdp.Mode) (*Registry, *cdp.Session, *cdptest.Browser, *fakeWorlds) {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{Policy: cdp.NewPolicy(mode)})
	fw := &fakeWorlds{fake: fake}
	fw.nextCtx.Store(10)
	fake.Handle("Page.createIsolatedWorld", func(cdptest.Request) (any, error) {
		return map[string]any{"executionContextId": fw.nextCtx.Add(1)}, nil
	})
	fake.Handle("Runtime.evaluate", func(r cdptest.Request) (any, error) {
		var p struct {
			ContextID int64 `json:"contextId"`
		}
		_ = r.Decode(&p)
		return map[string]any{"result": map[string]any{"type": "object", "objectId": fmt.Sprintf("H%d", p.ContextID)}}, nil
	})
	fake.Handle("Runtime.callFunctionOn", func(cdptest.Request) (any, error) {
		return map[string]any{"result": map[string]any{"type": "number", "value": 42}}, nil
	})
	r, err := New(conn, "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	s, err := fake.Attach(ctxT(t), conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	return r, s, fake, fw
}

func requests(fake *cdptest.Browser, method string) []cdptest.Request {
	var out []cdptest.Request
	for _, r := range fake.Requests() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

func TestRandomName(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]{10,16}$`)
	seen := map[string]bool{}
	lengths := map[int]bool{}
	for range 2000 {
		n := RandomName()
		if !re.MatchString(n) {
			t.Fatalf("name %q", n)
		}
		seen[n] = true
		lengths[len(n)] = true
	}
	if len(seen) < 1990 {
		t.Errorf("only %d distinct names in 2000", len(seen))
	}
	if len(lengths) < 5 {
		t.Errorf("lengths not spread: %v", lengths)
	}
	if _, err := New(nil, "Bad-Name", Options{}); err == nil {
		t.Error("a malformed world name was accepted")
	}
}

func TestIsolatedCreatesOnceAndCaches(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	if w.FrameID != cdproto.FrameID(s.TargetID()) || w.ContextID != 11 || w.Handle != "H11" {
		t.Errorf("world = %+v", w)
	}
	creates := requests(fake, "Page.createIsolatedWorld")
	var p struct {
		FrameID     string `json:"frameId"`
		WorldName   string `json:"worldName"`
		GrantAccess *bool  `json:"grantUniveralAccess"`
	}
	if err := creates[0].Decode(&p); err != nil || p.WorldName != r.Name() || p.FrameID != string(s.TargetID()) ||
		p.GrantAccess == nil || *p.GrantAccess {
		t.Errorf("createIsolatedWorld params = %s", creates[0].Params)
	}
	w2, err := r.Isolated(ctxT(t), s, cdproto.FrameID(s.TargetID()))
	if err != nil || w2 != w {
		t.Errorf("second lookup = %+v, %v", w2, err)
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 1 {
		t.Errorf("%d creations, want 1", n)
	}
	if !r.IsOurContext(s, 11) || r.IsOurContext(s, 12) || r.Len(s) != 1 {
		t.Error("validator state is wrong")
	}
}

func TestNavigationInvalidates(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": string(w.FrameID), "loaderId": "L2"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, func() bool { return !r.IsOurContext(s, w.ContextID) })
	w2, err := r.Isolated(ctxT(t), s, "")
	if err != nil || w2.ContextID == w.ContextID {
		t.Errorf("after navigation = %+v, %v", w2, err)
	}
	// A detached frame is forgotten entirely.
	child, err := r.Isolated(ctxT(t), s, "child")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("S1", "Page.frameDetached", map[string]any{"frameId": "child", "reason": "remove"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, func() bool { return !r.IsOurContext(s, child.ContextID) })
	if got := r.Frames(s); !slices.Equal(got, []cdproto.FrameID{w.FrameID}) {
		t.Errorf("frames = %v", got)
	}
}

// waitFor waits until cond holds, re-checking whenever the registry's cache
// changes.
func waitFor(t *testing.T, r *Registry, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		r.mu.Lock()
		ch := r.changed
		r.mu.Unlock()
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

func TestWorldCreatedDuringNavigationIsDiscarded(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	var calls atomic.Int32
	pending := make(chan cdptest.Request, 1)
	fake.Handle("Page.createIsolatedWorld", func(req cdptest.Request) (any, error) {
		if calls.Add(1) == 1 {
			pending <- req
			return nil, cdptest.ErrNoReply
		}
		return map[string]any{"executionContextId": 21}, nil
	})
	type result struct {
		w   World
		err error
	}
	done := make(chan result, 1)
	go func() {
		w, err := r.Isolated(ctxT(t), s, "")
		done <- result{w, err}
	}()
	req := <-pending
	// The frame navigates while the creation is in flight.
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": string(s.TargetID())}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		fw := r.sessions["S1"].frames[cdproto.FrameID(s.TargetID())]
		return fw != nil && fw.gen == 1
	})
	if err := fake.Reply(req.ID, req.SessionID, map[string]any{"executionContextId": 20}); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil || res.w.ContextID != 21 {
		t.Fatalf("world = %+v, %v; want the one created after the navigation", res.w, res.err)
	}
	if r.IsOurContext(s, 20) {
		t.Error("the stale world is still accepted by the validator")
	}
}

func TestStaleHandleRetries(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	var calls atomic.Int32
	fake.Handle("Runtime.callFunctionOn", func(req cdptest.Request) (any, error) {
		if calls.Add(1) == 1 {
			return nil, &cdptest.Error{Code: -32000, Message: "Cannot find context with specified id"}
		}
		return map[string]any{"result": map[string]any{"type": "string", "value": "ok"}}, nil
	})
	var out string
	if err := r.CallValue(ctxT(t), s, "", "function(){return 'ok'}", nil, &out); err != nil || out != "ok" {
		t.Fatalf("CallValue = %q, %v", out, err)
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 2 {
		t.Errorf("%d creations, want 2 (one after the stale handle)", n)
	}
	calls2 := requests(fake, "Runtime.callFunctionOn")
	var p struct {
		ObjectID string `json:"objectId"`
	}
	_ = calls2[1].Decode(&p)
	if p.ObjectID != "H12" {
		t.Errorf("retry used handle %q, want the new world's", p.ObjectID)
	}
}

func TestCallSendsOnlyThroughTheHandle(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	if _, err := r.Call(ctxT(t), s, "", "function(a,b){return a+b}", []any{1, "x"}, CallOptions{ReturnByValue: true, UserGesture: true}); err != nil {
		t.Fatal(err)
	}
	c := requests(fake, "Runtime.callFunctionOn")[0]
	var p struct {
		ObjectID            string           `json:"objectId"`
		ExecutionContextID  int64            `json:"executionContextId"`
		FunctionDeclaration string           `json:"functionDeclaration"`
		Arguments           []map[string]any `json:"arguments"`
		ReturnByValue       bool             `json:"returnByValue"`
		UserGesture         bool             `json:"userGesture"`
		ObjectGroup         string           `json:"objectGroup"`
	}
	if err := c.Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p.ObjectID != "H11" || p.ExecutionContextID != 0 || !p.ReturnByValue || !p.UserGesture || p.ObjectGroup != r.Name() ||
		len(p.Arguments) != 2 || p.Arguments[1]["value"] != "x" {
		t.Errorf("callFunctionOn params = %s", c.Params)
	}
}

func TestExceptionBecomesEvalError(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	fake.Handle("Runtime.callFunctionOn", func(cdptest.Request) (any, error) {
		return map[string]any{
			"result": map[string]any{"type": "object"},
			"exceptionDetails": map[string]any{"exceptionId": 1, "text": "Uncaught", "lineNumber": 0, "columnNumber": 5,
				"exception": map[string]any{"type": "object", "description": "TypeError: x is not a function\n    at <anonymous>:1:5"}},
		}, nil
	})
	_, err := r.Evaluate(ctxT(t), s, "", "x()", CallOptions{})
	var ae *action.Error
	var ee *ExceptionError
	if !errors.As(err, &ae) || ae.Code != CodeEvalError || !strings.Contains(ae.Message, "TypeError: x is not a function") ||
		strings.Contains(ae.Message, "at <anonymous>") || !errors.As(err, &ee) {
		t.Fatalf("err = %v", err)
	}
}

func TestEvaluateRefusesSourceURL(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	before := len(fake.Requests())
	_, err := r.Evaluate(ctxT(t), s, "", "1\n//# sourceURL=evil.js", CallOptions{})
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Fatalf("err = %v", err)
	}
	if len(fake.Requests()) != before {
		t.Errorf("something was sent: %v", fake.Methods()[before:])
	}
	if _, err := r.Evaluate(ctxT(t), s, "", "1+1", CallOptions{ReturnByValue: true}); err != nil {
		t.Fatal(err)
	}
	c := requests(fake, "Runtime.callFunctionOn")[0]
	if !strings.Contains(string(c.Params), `"1+1"`) || !strings.Contains(string(c.Params), "eval") {
		t.Errorf("evaluate params = %s", c.Params)
	}
}

func TestValidatorGuardsContextsAndWorlds(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)
	before := len(fake.Requests())
	// A context id that is not one of our worlds counts as the main world.
	err = s.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "1", "contextId": 999}, nil)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("foreign context: %v", err)
	}
	err = s.Call(ctx, "DOM.resolveNode", map[string]any{"backendNodeId": 5, "executionContextId": 999}, nil)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("foreign context for resolveNode: %v", err)
	}
	err = s.Call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": "1", "worldName": "otherworldname"}, nil)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("foreign init-script world: %v", err)
	}
	err = s.Call(ctx, "Runtime.addBinding", map[string]any{"name": "f", "executionContextName": "otherworldname"}, nil)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("foreign binding world: %v", err)
	}
	if len(fake.Requests()) != before {
		t.Fatalf("refused calls were sent: %v", fake.Methods()[before:])
	}
	// Ours pass.
	for _, c := range []struct {
		method string
		params map[string]any
	}{
		{"Runtime.evaluate", map[string]any{"expression": "1", "contextId": w.ContextID}},
		{"DOM.resolveNode", map[string]any{"backendNodeId": 5, "executionContextId": w.ContextID}},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": "1", "worldName": r.Name()}},
	} {
		if err := s.Call(ctx, c.method, c.params, nil); err != nil {
			t.Errorf("%s with our world: %v", c.method, err)
		}
	}
	// Another session's context id is not ours on this session.
	s2, err := fake.Attach(ctx, s.Conn(), "", "S2", "page")
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "1", "contextId": w.ContextID}, nil); action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("context of another session accepted: %v", err)
	}
	// After Close nothing counts as ours.
	r.Close()
	if err := s.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "1", "contextId": w.ContextID}, nil); action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("after Close: %v", err)
	}
}

func TestBindingsFollowNewWorlds(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	ctx := ctxT(t)
	if err := r.AddBinding(ctx, s, "not valid"); err == nil {
		t.Error("an invalid binding name was accepted")
	}
	name := RandomName()
	if err := r.AddBinding(ctx, s, name); err != nil {
		t.Fatal(err)
	}
	b := requests(fake, "Runtime.addBinding")
	if len(b) != 1 || !strings.Contains(string(b[0].Params), `"executionContextName":"`+r.Name()+`"`) {
		t.Fatalf("addBinding = %v", b)
	}
	if _, err := r.Isolated(ctx, s, ""); err != nil {
		t.Fatal(err)
	}
	// A new document gets a new world; it is created at once and the
	// binding is added to it again.
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": string(s.TargetID())}}); err != nil {
		t.Fatal(err)
	}
	if err := fake.WaitCount(ctx, "Runtime.addBinding", 3); err != nil {
		t.Fatalf("binding not re-added after navigation: %v (%v)", err, fake.Methods())
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 2 {
		t.Errorf("%d world creations, want 2", n)
	}
}

func TestCallMainWorld(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	fake.Handle("Runtime.callFunctionOn", func(req cdptest.Request) (any, error) {
		var p struct {
			ObjectID string `json:"objectId"`
		}
		_ = req.Decode(&p)
		if p.ObjectID == "MAINDOC" {
			return map[string]any{"result": map[string]any{"type": "string", "value": "page-global"}}, nil
		}
		return map[string]any{"result": map[string]any{"type": "object", "objectId": "ISODOC"}}, nil
	})
	fake.Handle("DOM.describeNode", func(cdptest.Request) (any, error) {
		return map[string]any{"node": map[string]any{"nodeId": 0, "backendNodeId": 77, "nodeType": 9, "nodeName": "#document", "localName": "", "nodeValue": ""}}, nil
	})
	fake.Handle("DOM.resolveNode", func(cdptest.Request) (any, error) {
		return map[string]any{"object": map[string]any{"type": "object", "objectId": "MAINDOC"}}, nil
	})

	before := len(fake.Requests())
	var out string
	err := r.CallMainWorld(ctxT(t), s, "", "function(){return window.secretGlobal}", nil, &out)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Fatalf("without a grant: %v", err)
	}
	if len(fake.Requests()) != before {
		t.Fatalf("calls were sent without a grant: %v", fake.Methods()[before:])
	}

	ctx := cdp.WithGrant(ctxT(t), cdp.GrantMainWorld, "test, world=main")
	if err := r.CallMainWorld(ctx, s, "", "function(){return window.secretGlobal}", nil, &out); err != nil || out != "page-global" {
		t.Fatalf("CallMainWorld = %q, %v", out, err)
	}
	var methods []string
	for _, m := range fake.Methods()[before:] {
		if m != "Page.createIsolatedWorld" && m != "Runtime.evaluate" {
			methods = append(methods, m)
		}
	}
	want := []string{"Runtime.callFunctionOn", "DOM.describeNode", "DOM.resolveNode", "Runtime.callFunctionOn", "Runtime.releaseObjectGroup"}
	if !slices.Equal(methods, want) {
		t.Errorf("calls = %v, want %v", methods, want)
	}
	rn := requests(fake, "DOM.resolveNode")[0]
	if strings.Contains(string(rn.Params), "executionContextId") || !strings.Contains(string(rn.Params), `"backendNodeId":77`) {
		t.Errorf("resolveNode params = %s", rn.Params)
	}
	entries := s.Conn().Audit().Entries()
	granted := false
	for _, e := range entries {
		if e.Method == "DOM.resolveNode" && e.Verdict == cdp.VerdictGranted && e.GrantReason == "test, world=main" {
			granted = true
		}
	}
	if !granted {
		t.Error("the main-world grant was not audited")
	}
}

func TestCallMainWorldRefusedWhenStrict(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStrict)
	before := len(fake.Requests())
	ctx := cdp.WithGrant(ctxT(t), cdp.GrantMainWorld, "test")
	err := r.CallMainWorld(ctx, s, "", "function(){return 1}", nil, nil)
	if action.CodeOf(err) != cdp.CodeMainWorldRefused {
		t.Fatalf("err = %v", err)
	}
	if len(fake.Requests()) != before {
		t.Errorf("calls were sent: %v", fake.Methods()[before:])
	}
}

func TestWorkersAndBrowserSessionHaveNoWorlds(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := fake.Attach(ctxT(t), s.Conn(), "S1", "W1", "worker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Isolated(ctxT(t), w, ""); action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Errorf("worker: %v", err)
	}
	if _, err := r.Isolated(ctxT(t), s.Conn().Browser(), ""); err == nil {
		t.Error("browser session accepted")
	}
}

func TestSessionEndForgetsWorlds(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Detach("", target.SessionID("S1")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.sessions["S1"] == nil
	})
	if r.IsOurContext(s, w.ContextID) {
		t.Error("a detached session's world is still accepted")
	}
	if _, err := r.Isolated(ctxT(t), s, ""); !errors.Is(err, cdp.ErrSessionDetached) {
		t.Errorf("Isolated on a detached session: %v", err)
	}
}

func TestStartedLoadingStopsAcceptingTheContext(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("S1", "Page.frameStartedLoading", map[string]any{"frameId": string(w.FrameID)}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, func() bool { return !r.IsOurContext(s, w.ContextID) })
	if w2, err := r.Isolated(ctxT(t), s, ""); err != nil || w2.ContextID == w.ContextID {
		t.Errorf("after the load started = %+v, %v", w2, err)
	}
}

func TestSameDocumentNavigationKeepsTheWorld(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	w, err := r.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	frame := string(w.FrameID)
	stopped := s.Listen("Page.frameStoppedLoading")
	defer stopped.Close()
	// emit sends events and returns once the session has handled them all.
	emit := func(events ...map[string]any) {
		t.Helper()
		for _, ev := range events {
			if err := fake.Emit("S1", ev["method"].(string), ev["params"]); err != nil {
				t.Fatal(err)
			}
		}
		if err := fake.Emit("S1", "Page.frameStoppedLoading", map[string]any{"frameId": frame}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stopped.C():
		case <-time.After(5 * time.Second):
			t.Fatal("the events were not handled")
		}
	}
	ev := func(method string, params map[string]any) map[string]any {
		return map[string]any{"method": method, "params": params}
	}
	started := func(typ string) map[string]any {
		return ev("Page.frameStartedNavigating", map[string]any{"frameId": frame, "url": "https://a.test/", "loaderId": "L1", "navigationType": typ})
	}
	loading := ev("Page.frameStartedLoading", map[string]any{"frameId": frame})
	within := ev("Page.navigatedWithinDocument", map[string]any{"frameId": frame, "url": "https://a.test/#x", "navigationType": "fragment"})

	// What Chrome sends for history.back() within the document, then for
	// history.pushState and a fragment change, which report no start.
	emit(started("historySameDocument"), loading, within)
	emit(loading, within)
	emit(started("sameDocument"), loading, within)
	if !r.IsOurContext(s, w.ContextID) || r.Len(s) != 1 {
		t.Fatalf("a same-document navigation dropped the world: ours=%v, %d worlds", r.IsOurContext(s, w.ContextID), r.Len(s))
	}
	if w2, err := r.Isolated(ctxT(t), s, ""); err != nil || w2 != w {
		t.Errorf("after same-document navigations = %+v, %v", w2, err)
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 1 {
		t.Errorf("%d world creations, want 1", n)
	}

	// A cross-document navigation still stops accepting the context as
	// soon as it starts.
	for _, typ := range []string{"differentDocument", "reload", "historyDifferentDocument"} {
		cur, err := r.Isolated(ctxT(t), s, "")
		if err != nil {
			t.Fatal(err)
		}
		emit(started(typ))
		if r.IsOurContext(s, cur.ContextID) || r.Len(s) != 0 {
			t.Errorf("%s navigation start kept context %d", typ, cur.ContextID)
		}
	}
}

func TestBindingsOnlyFollowFramesThatHadAWorld(t *testing.T) {
	r, s, fake, _ := setup(t, cdp.ModeStandard)
	ctx := ctxT(t)
	if err := r.AddBinding(ctx, s, RandomName()); err != nil {
		t.Fatal(err)
	}
	// Navigations of frames that never had a world create nothing.
	for _, f := range []string{string(s.TargetID()), "child"} {
		if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": f}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Isolated(ctx, s, "other"); err != nil {
		t.Fatal(err)
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 1 {
		t.Errorf("%d world creations, want only the one asked for", n)
	}
	// The frame that had one gets it back after a navigation.
	if err := fake.Emit("S1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "other"}}); err != nil {
		t.Fatal(err)
	}
	if err := fake.WaitCount(ctx, "Page.createIsolatedWorld", 2); err != nil {
		t.Fatalf("the world was not recreated: %v", err)
	}
	if n := len(requests(fake, "Page.createIsolatedWorld")); n != 2 {
		t.Errorf("%d world creations, want 2", n)
	}
}
