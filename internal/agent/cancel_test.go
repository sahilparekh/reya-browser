package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A call cancelled while its browser is being found is reported as cancelled, not as the
// failure the cancellation caused on the way.
func TestCancelledDuringDiscoveryIsReportedAsCancelled(t *testing.T) {
	started := make(chan struct{})
	_, a, _ := reviewService(t, func(o *runtime.Options) {
		o.Resolve = func(ctx context.Context, _ string) (browser.Binary, error) {
			close(started)
			<-ctx.Done()
			return browser.Binary{}, action.New("BROWSER_NOT_FOUND", "no browser was found", "Install Chrome.")
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(WithCaller(context.Background(), session.Caller{Owner: "review:a"}))
	go func() {
		<-started
		cancel()
	}()
	done := make(chan *tools.Result, 1)
	go func() {
		done <- reg.Invoke(ctx, &tools.Call{Tool: "open", Args: json.RawMessage(`{"url":"https://app.test/"}`), Owner: "review:a"})
	}()
	select {
	case r := <-done:
		if r.Error == nil || r.Error.Code != action.CodeCancelled {
			t.Fatalf("result = %+v", r.Error)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not end")
	}
}

// finish turns any failure of a call whose context was cancelled into CANCELLED, and leaves a
// completed action alone.
func TestFinishReportsCancellation(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, _ := a.finish(ctx, &tools.Call{Tool: "click"}, nil, nil, action.New("ELEMENT_NOT_FOUND", "no element", "snapshot"))
	if r.OK || r.Error == nil || r.Error.Code != action.CodeCancelled {
		t.Errorf("error = %+v", r.Error)
	}
	r, _ = a.finish(ctx, &tools.Call{Tool: "click"}, &tools.Result{OK: true, Changed: true}, nil, nil)
	if !r.OK || r.Error != nil {
		t.Errorf("a completed action became %+v", r.Error)
	}
	// Deadlines are not cancellations.
	dctx, dcancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dcancel()
	r, _ = a.finish(dctx, &tools.Call{Tool: "wait"}, nil, nil, action.New("WAIT_TIMEOUT", "no match", "retry"))
	if r.Error == nil || r.Error.Code != "WAIT_TIMEOUT" {
		t.Errorf("deadline = %+v", r.Error)
	}
}

// A TAB_HIDDEN refusal from the page engine reaches the agent with its message and hint whole:
// they say how to bring the window forward.
func TestTabHiddenHintReachesTheAgent(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	const msg = "t2 is in the background of a window that is not in front; switching to it would bring the browser in front of the person's work"
	const hint = "Switch to the tab first (select it), which brings its window forward, or ask the user to bring the browser window to the front."
	r, _ := a.finish(context.Background(), &tools.Call{Tool: "click"}, nil, nil, action.New(action.CodeTabHidden, msg, hint))
	for _, mode := range []tools.Mode{tools.ModeText, tools.ModeJSON} {
		out := a.Render(r, mode)
		if !strings.Contains(out, "TAB_HIDDEN") || !strings.Contains(out, msg) || !strings.Contains(out, hint) {
			t.Errorf("%v rendering lost part of the error:\n%s", mode, out)
		}
	}
}
