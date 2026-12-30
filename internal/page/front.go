package page

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
)

// Activation says what input to a tab in the background of its window
// does. A hidden tab produces no frames, so the browser holds pointer
// input until it times out, and pages can tell input to a hidden tab is
// not a person's: the tab has to be the window's active tab first.
//
// What the browser allows, as observed with a headed browser on macOS:
// making a tab active (Target.activateTarget or Page.bringToFront) also
// brings its window, and the browser application, in front of other
// applications. Only when the browser is already the frontmost application
// and the tab's window has the focus does switching tabs leave every other
// window where it is. There is no call that makes a tab active inside a
// window that is behind another application without raising it. The
// active tab of a window that is behind other applications stays visible
// and takes input, so only tab switches are affected. On Windows that holds
// because every launch turns off the feature that hides covered windows
// (browser.DisabledFeatures); a minimized window is hidden everywhere.
type Activation string

const (
	// ActivateDefault is ActivateRaise, or ActivateNever when
	// Options.NoActivate is set.
	ActivateDefault Activation = ""
	// ActivateRaise makes the tab active, raising its window (and the
	// browser) in front of other applications if needed. In a headless
	// browser nothing is shown, so this is the right mode there.
	ActivateRaise Activation = "raise"
	// ActivateInWindow makes the tab active only when that does not raise
	// anything: its window already has the focus (one of its tabs is shown
	// and its document has the focus). Otherwise input fails with
	// TAB_HIDDEN, with a hint. This is the mode for a headed browser that
	// shares the screen with a person.
	ActivateInWindow Activation = "in-window"
	// ActivateNever never changes the active tab: input to a hidden tab
	// fails with TAB_HIDDEN.
	ActivateNever Activation = "never"
)

// activation returns the mode in effect.
func (p *Page) activation() Activation {
	switch p.o.Activation {
	case ActivateRaise, ActivateInWindow, ActivateNever:
		return p.o.Activation
	}
	if p.o.NoActivate {
		return ActivateNever
	}
	return ActivateRaise
}

// jsHidden reports whether the document is hidden (a background tab).
const jsHidden = `function(){return document.visibilityState==='hidden'}`

// jsShownFocused reports whether the document is shown and has the focus:
// its window is the focused window of the frontmost application.
const jsShownFocused = `function(){return document.visibilityState==='visible'&&document.hasFocus()}`

// frontDriver wraps the input driver. Before input it makes a hidden tab
// active (see Activation). While input is in flight it watches for what
// stops the browser from answering: a JavaScript dialog the input opened
// holds the input call until the dialog closes, and a tab the input closed
// never answers. Either ends the call at once with errInputDialog or
// errInputClosedTab, which the action turns into a result saying so.
type frontDriver struct {
	input.Driver
	p *Page
}

var (
	errInputDialog    = errors.New("a JavaScript dialog opened during the input")
	errInputClosedTab = errors.New("the input closed the tab")
)

// InputsSent counts the input calls (clicks, moves, key presses, text
// insertions, drags, wheel turns) this page has sent to the browser. Read
// it before and after an action to learn whether the action sent input.
func (p *Page) InputsSent() uint64 { return p.inputs.Load() }

// dialogSignal returns a channel closed when a dialog opens (already
// closed while one is open).
func (p *Page) dialogSignal() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dialogSig
}

// run sends one input call through fn.
func (d frontDriver) run(ctx context.Context, fn func(context.Context) error) error {
	if open, msg := d.p.dialogOpen(); open {
		return action.DialogOpen(d.p.Mask(msg))
	}
	if err := d.p.front(ctx); err != nil {
		return err
	}
	sig := d.p.dialogSignal()
	d.p.inputs.Add(1)
	start := time.Now()
	ictx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- fn(ictx) }()
	select {
	case err := <-done:
		if err != nil && d.p.closedByInput(ctx, err, start) {
			return errInputClosedTab
		}
		return err
	case <-sig:
	case <-d.p.s.Done():
	}
	// The call may have finished at the same moment.
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
	default:
	}
	select {
	case <-d.p.s.Done():
		if !d.p.inputSentSince(start) {
			return action.TargetClosed(d.p.o.Tab)
		}
		return errInputClosedTab
	default:
		return errInputDialog
	}
}

// closeWait is how long an input call that failed because its target went
// away waits for the tab's session to end: the browser may answer (or
// fail) the call before it reports the tab closed.
const closeWait = 2 * time.Second

// closedByInput reports whether err, from an input call started at start,
// means the input closed the tab: the tab is gone (or goes within
// closeWait, when err says the target went away) and input reached the
// browser after start. A tab closed before any input was sent is not the
// input's doing; that stays an error.
func (p *Page) closedByInput(ctx context.Context, err error, start time.Time) bool {
	if !p.closed(err) && !targetGone(err) {
		return false
	}
	if !p.inputSentSince(start) {
		return false
	}
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-p.s.Done():
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	select {
	case <-p.s.Done():
		return true
	default:
		return false
	}
}

// targetGone reports errors a call gets when its target went away under
// it: the session detached, or the browser answered for a target it had
// already dropped.
func targetGone(err error) bool {
	if errors.Is(err, cdp.ErrSessionDetached) {
		return true
	}
	var pe *cdp.ProtocolError
	if !errors.As(err, &pe) {
		return false
	}
	m := strings.ToLower(pe.Message)
	return strings.Contains(m, "session with given id not found") || strings.Contains(m, "target closed") ||
		strings.Contains(m, "no target with given id") || strings.Contains(m, "navigated or closed")
}

// inputSentSince reports whether an input call went out on the tab's
// session at or after start. The connection's audit records each call just
// before it is written; a call made after the session ended is refused
// without being written, so it leaves no entry.
func (p *Page) inputSentSince(start time.Time) bool {
	a := p.s.Conn().Audit()
	if a == nil {
		return true
	}
	es := a.Entries()
	id := string(p.s.ID())
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		if !e.Time.Before(start) && e.SessionID == id && strings.HasPrefix(e.Method, "Input.") && e.Verdict != cdp.VerdictDenied && !e.WriteFailed {
			return true
		}
	}
	return false
}

// closed reports whether the tab is gone, after a call failed with err.
func (p *Page) closed(err error) bool {
	select {
	case <-p.s.Done():
		return true
	default:
	}
	return errors.Is(err, cdp.ErrSessionDetached)
}

func (d frontDriver) front(ctx context.Context) error { return d.p.front(ctx) }

// front makes a hidden tab active, as the activation mode allows. Actions
// call it before they measure the page too: activating a tab can resize
// its viewport.
func (p *Page) front(ctx context.Context) error {
	var hidden bool
	if err := p.o.Worlds.CallValue(ctx, p.s, "", jsHidden, nil, &hidden); err != nil || !hidden {
		return nil //nolint:nilerr // between documents: send the input anyway
	}
	switch p.activation() {
	case ActivateNever:
		return action.TabHidden(p.o.Tab)
	case ActivateInWindow:
		if !p.windowFocused(ctx) {
			return tabBehind(p.o.Tab)
		}
		if _, err := cdproto.Call(ctx, p.s.Conn().Browser(), target.ActivateTarget, target.ActivateTargetParams{TargetID: p.s.TargetID()}); err != nil {
			return err
		}
		_ = p.waitShown(ctx)
	default:
		if _, err := cdproto.Call(ctx, p.s, page.BringToFront, cdproto.Empty{}); err != nil {
			return err
		}
		// The switch completes asynchronously, and in a browser without a window it may not
		// show a tab of another window at all; the browser would then hold every input event
		// until its own timeout (many, for a humanized pointer path). Make sure the tab shows,
		// through the target's activation if need be, or fail at once.
		if !p.waitShown(ctx) {
			if _, err := cdproto.Call(ctx, p.s.Conn().Browser(), target.ActivateTarget, target.ActivateTargetParams{TargetID: p.s.TargetID()}); err != nil {
				return err
			}
			if !p.waitShown(ctx) {
				return action.New(action.CodeTabHidden, tabName(p.o.Tab)+" stayed in the background after it was brought to the front, so no input was sent",
					"Switch to the tab (tabs action=switch), then retry.")
			}
		}
	}
	p.waitDrawn(ctx)
	p.mu.Lock()
	p.activated = true
	p.mu.Unlock()
	return nil
}

// tabBehind is TAB_HIDDEN for a tab whose window is not in front: making
// it active would raise the window over what the person is doing.
func tabBehind(tab string) *action.Error {
	if tab == "" {
		tab = "the tab"
	}
	return action.New(action.CodeTabHidden,
		tab+" is not shown, and its window is not in front: another tab of the window is selected, or the window is minimized; showing it would bring the browser in front of the person's work",
		"Switch to the tab first (select it), which brings its window forward, or ask the user to restore the browser window and bring it to the front.")
}

// windowFocused reports whether the page's window has the focus: one of
// its tabs is shown and its document has the focus. Then switching tabs
// inside it raises nothing.
func (p *Page) windowFocused(ctx context.Context) bool {
	if p.o.Manager == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	b := p.s.Conn().Browser()
	mine, err := cdproto.Call(ctx, b, browser.GetWindowForTarget, browser.GetWindowForTargetParams{TargetID: p.s.TargetID()})
	if err != nil {
		return false
	}
	for _, i := range p.o.Manager.Pages() {
		if i.TargetID == p.s.TargetID() || !i.Attached || i.Crashed {
			continue
		}
		t := p.o.Manager.Target(i.TargetID)
		if t == nil || t.Session() == nil {
			continue
		}
		w, err := cdproto.Call(ctx, b, browser.GetWindowForTarget, browser.GetWindowForTargetParams{TargetID: i.TargetID})
		if err != nil || w.WindowID != mine.WindowID {
			continue
		}
		var ok bool
		// A tab with a dialog open does not answer; do not wait for it.
		cctx, c := context.WithTimeout(ctx, 500*time.Millisecond)
		err = p.o.Worlds.CallValue(cctx, t.Session(), "", jsShownFocused, nil, &ok)
		c()
		if err == nil && ok {
			return true
		}
	}
	return false
}

// waitDrawn waits until the tab's documents, its cross-site frames
// included, drew after the tab was made active (each at most drawTimeout,
// all at once). A hidden tab draws nothing, and the browser picks the
// frame that receives pointer input from what was last drawn: input sent
// before the frames redraw can go to a stale place, or to a cross-site
// frame's owner in the parent page instead of the frame. A frame that
// does not draw in time (one scrolled out of view may never) is left to
// the action's own checks.
func (p *Page) waitDrawn(ctx context.Context) {
	sessions := []*cdp.Session{p.s}
	for i := 0; i < len(sessions) && i < 64; i++ {
		sessions = append(sessions, p.childFrames(sessions[i])...)
	}
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dctx, cancel := context.WithTimeout(ctx, drawTimeout)
			defer cancel()
			_ = p.o.Worlds.CallValue(dctx, s, "", jsDrawn, nil, nil)
		}()
	}
	wg.Wait()
}

// waitShown waits briefly for the tab to become visible after it was made
// active (the switch completes asynchronously) and reports whether it is.
// A document that cannot be read (between documents) counts as shown.
func (p *Page) waitShown(ctx context.Context) bool {
	deadline := time.Now().Add(shownTimeout)
	for {
		var hidden bool
		if err := p.o.Worlds.CallValue(ctx, p.s, "", jsHidden, nil, &hidden); err != nil || !hidden {
			return true
		}
		if time.Now().After(deadline) || !sleep(ctx, 20*time.Millisecond) {
			return false
		}
	}
}

// shownTimeout bounds the wait for a tab to show after it was made active; a
// loaded machine can take seconds.
const shownTimeout = 3 * time.Second

// moveAnswerTimeout bounds how long a pointer move may go unanswered. The
// browser holds pointer input to a tab that draws nothing (hidden, or a
// window it does not draw) until its own timeout, which a humanized path of
// many moves multiplies into minutes. A move is harmless if it arrives late,
// so it alone is given up on; key and button input is always awaited, so
// none of it can land after the action ended.
const moveAnswerTimeout = 10 * time.Second

// tabName is a tab's label for a message ("the tab" when not known).
func tabName(tab string) string {
	if tab == "" {
		return "the tab"
	}
	return tab
}

func (d frontDriver) Move(ctx context.Context, s *cdp.Session, to input.Point, mods input.Mods) error {
	return d.run(ctx, func(ctx context.Context) error {
		mctx, cancel := context.WithTimeout(ctx, moveAnswerTimeout)
		defer cancel()
		err := d.Driver.Move(mctx, s, to, mods)
		if err != nil && ctx.Err() == nil && errors.Is(mctx.Err(), context.DeadlineExceeded) {
			return action.New(action.CodeTabHidden, tabName(d.p.o.Tab)+" did not take pointer input for 10 s: the browser is not drawing it (in the background, or overloaded)",
				"Switch to the tab (tabs action=switch), then retry.")
		}
		return err
	})
}

// Click bounds the pointer travel before the press like Move (each move of a humanized path,
// while no button is held); the press and the release are always awaited.
func (d frontDriver) Click(ctx context.Context, s *cdp.Session, t input.Target, o input.ClickOpts) error {
	return d.run(ctx, func(ctx context.Context) error {
		cctx := withInput(ctx, func(co *input.CallOptions) { co.MoveTimeout = moveAnswerTimeout })
		err := d.Driver.Click(cctx, s, t, o)
		if errors.Is(err, input.ErrMoveUnanswered) {
			return action.New(action.CodeTabHidden, tabName(d.p.o.Tab)+" did not take pointer input for 10 s: the browser is not drawing it (in the background, or overloaded)",
				"Switch to the tab (tabs action=switch), then retry.")
		}
		return err
	})
}

func (d frontDriver) Down(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.Down(ctx, s, at, b, mods, count) })
}

func (d frontDriver) Up(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.Up(ctx, s, at, b, mods, count) })
}

func (d frontDriver) Wheel(ctx context.Context, s *cdp.Session, at input.Point, dx, dy float64) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.Wheel(ctx, s, at, dx, dy) })
}

func (d frontDriver) Key(ctx context.Context, s *cdp.Session, c input.Chord, kind input.KeyKind) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.Key(ctx, s, c, kind) })
}

func (d frontDriver) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.InsertText(ctx, s, text) })
}

func (d frontDriver) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	return d.run(ctx, func(ctx context.Context) error { return d.Driver.TypeText(ctx, s, text) })
}

func (d frontDriver) Drag(ctx context.Context, s *cdp.Session, from, to input.Target, steps int) (input.DragResult, error) {
	var res atomic.Pointer[input.DragResult]
	err := d.run(ctx, func(ctx context.Context) error {
		r, err := d.Driver.Drag(ctx, s, from, to, steps)
		res.Store(&r)
		return err
	})
	if r := res.Load(); r != nil && err == nil {
		return *r, nil
	}
	return input.DragResult{}, err
}
