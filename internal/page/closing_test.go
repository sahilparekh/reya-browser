package page

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// closeOrder says when a closesTab driver closes the tab, relative to the
// input it sends.
type closeOrder int

const (
	// closeBeforeInput: the tab closes before any input is sent.
	closeBeforeInput closeOrder = iota
	// closeDetachesCall: input reaches the tab, then the session ends
	// before the rest of the input is answered.
	closeDetachesCall
	// closeAnswersFirst: input reaches the tab, and the browser fails the
	// call for a target it dropped before it reports the tab closed.
	closeAnswersFirst
)

// closesTab is a driver that closes its tab around the input it sends, in
// a fixed order, standing for a page that closes itself on input.
type closesTab struct {
	input.Driver
	order closeOrder
	close func()
}

func (d closesTab) Click(ctx context.Context, s *cdp.Session, t input.Target, o input.ClickOpts) error {
	return d.do(ctx, s, func() error { return d.Driver.Move(ctx, s, t.Point, 0) },
		func() error { return d.Driver.Click(ctx, s, t, o) })
}

func (d closesTab) Key(ctx context.Context, s *cdp.Session, c input.Chord, kind input.KeyKind) error {
	return d.do(ctx, s, func() error { return d.Driver.Key(ctx, s, c, input.KeyDown) },
		func() error { return d.Driver.Key(ctx, s, c, kind) })
}

func (d closesTab) do(ctx context.Context, s *cdp.Session, first, rest func() error) error {
	closeAndWait := func() {
		d.close()
		select {
		case <-s.Done():
		case <-ctx.Done():
		}
	}
	switch d.order {
	case closeBeforeInput:
		closeAndWait()
		return rest()
	case closeDetachesCall:
		if err := first(); err != nil {
			return err
		}
		closeAndWait()
		return rest()
	default:
		if err := first(); err != nil {
			return err
		}
		go func() {
			time.Sleep(100 * time.Millisecond)
			d.close()
		}()
		return &cdp.ProtocolError{Method: "Input.dispatchMouseEvent", Code: -32001, Message: "Session with given id not found."}
	}
}

// An action whose input closed its tab succeeds and says the tab closed,
// whichever of the call's answer and the session's end comes first; a tab
// that closed before any input was sent is an error.
func TestInputThatClosesTab(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/plain.html", `<button id="b">Go</button>`)
	for _, tc := range []struct {
		name  string
		order closeOrder
		press bool
	}{
		{"click/before", closeBeforeInput, false},
		{"click/detach", closeDetachesCall, false},
		{"click/answer-first", closeAnswersFirst, false},
		{"press/before", closeBeforeInput, true},
		{"press/detach", closeDetachesCall, true},
		{"press/answer-first", closeAnswersFirst, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p *Page
			closeTab := func() {
				ctx, cancel := context.WithTimeout(context.Background(), scaled(5*time.Second))
				defer cancel()
				_ = e.b.Conn().Browser().Call(ctx, "Target.closeTarget", map[string]any{"targetId": p.s.TargetID()}, nil)
			}
			p = e.open(t, site+"/act/plain.html", func(o *Options) {
				o.Driver = closesTab{Driver: &input.Plain{}, order: tc.order, close: closeTab}
			})
			waitText(t, p, "Go")
			var r *action.Result
			if tc.press {
				r = p.Press(tctx(t), PressOptions{Keys: "Enter", Common: Common{Observe: "none"}})
			} else {
				r = p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}})
			}
			if tc.order == closeBeforeInput {
				mustFail(t, r, action.CodeTargetClosed)
				return
			}
			mustOK(t, r)
			if !hasNotice(r, "tab.closed") || !r.Changed {
				t.Fatalf("result = changed %v, notices %+v", r.Changed, r.Notices)
			}
		})
	}
}

// A key press that closes its own (script-opened) tab returns at once,
// saying so.
func TestPressClosingTabReturns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/opener.html", `<button id="o" onclick="window.open('/act/closer.html')">Open</button>`)
	serveHTML(e, "/act/closer.html", `<button id="c" autofocus onclick="window.close()">Continue</button>`)
	ctx := tctx(t)
	opener := e.open(t, site+"/act/opener.html")
	mustOK(t, opener.Click(ctx, ClickOptions{Locator: Locator{Target: "#o"}, Common: Common{Observe: "none"}}))
	info, err := e.m.WaitFor(ctx, func(i targets.Info) bool {
		return i.Type == "page" && i.Attached && strings.HasSuffix(i.URL, "/act/closer.html")
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(e.m.Target(info.TargetID), Options{Manager: e.m, Worlds: e.w, Tab: "t2"})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, p, "Continue")
	start := time.Now()
	r := mustOK(t, p.Press(ctx, PressOptions{Keys: "Enter", Locator: Locator{Target: "#c"}}))
	if d := time.Since(start); d > scaled(5*time.Second) {
		t.Fatalf("press took %v", d)
	}
	if !hasNotice(r, "tab.closed") || !r.Changed {
		t.Fatalf("result = changed %v, notices %+v", r.Changed, r.Notices)
	}
	mustFail(t, p.Press(ctx, PressOptions{Keys: "Enter"}), action.CodeTargetClosed)
}
