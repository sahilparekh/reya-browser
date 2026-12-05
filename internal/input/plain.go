package input

import (
	"context"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Plain is the direct driver: trusted events through Input.dispatchMouseEvent,
// Input.dispatchKeyEvent and Input.insertText, paced by Timing.
type Plain struct {
	// Timing paces events and shapes pointer paths. Nil means NoTiming.
	Timing Timing
	// Platform picks keyboard conventions (macOS editing commands). Empty
	// means HostPlatform.
	Platform Platform

	mu      sync.Mutex
	pointer map[string]pointerState // by session id
	// share, if set, is the driver whose pointer state this one reads and
	// writes, so a humanized driver and the plain sends it makes keep one
	// cursor per tab.
	share *Plain
}

type pointerState struct {
	at      Point
	buttons int64
}

// NewPlain returns a plain driver for the host platform.
func NewPlain() *Plain { return &Plain{} }

var _ Driver = (*Plain)(nil)

func (d *Plain) timing() Timing {
	if d.Timing == nil {
		return NoTiming{}
	}
	return d.Timing
}

func (d *Plain) platform() Platform {
	if d.Platform == "" {
		return HostPlatform
	}
	return d.Platform
}

func (d *Plain) state(s *cdp.Session) pointerState {
	if d.share != nil {
		return d.share.state(s)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pointer[string(s.ID())]
}

func (d *Plain) setState(s *cdp.Session, f func(*pointerState)) {
	if d.share != nil {
		d.share.setState(s, f)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pointer == nil {
		d.pointer = map[string]pointerState{}
	}
	st := d.pointer[string(s.ID())]
	f(&st)
	d.pointer[string(s.ID())] = st
}

// Position returns the last pointer position sent to s.
func (d *Plain) Position(s *cdp.Session) Point { return d.state(s).at }

func buttonBit(b Button) int64 {
	switch b {
	case Right:
		return 2
	case Middle:
		return 4
	default:
		return 1
	}
}

func mouseButton(b Button) cdpinput.MouseButton {
	switch b {
	case Right:
		return cdpinput.MouseButtonRight
	case Middle:
		return cdpinput.MouseButtonMiddle
	case "":
		return cdpinput.MouseButtonLeft
	default:
		return cdpinput.MouseButton(b)
	}
}

// mousePressure is the pressure a mouse reports while a button is down
// (Pointer Events: 0.5 for hardware without pressure sensing).
const mousePressure = 0.5

// mouse sends a mouse event. Every press, release and move goes through
// here, so each carries the pressure a real mouse reports: 0.5 while any
// button is down after the event, 0 otherwise (the protocol's default
// would make every pointerdown report 0, which no mouse does).
func (d *Plain) mouse(ctx context.Context, s *cdp.Session, p cdpinput.DispatchMouseEventParams) error {
	p.Force = 0
	if p.Buttons != 0 && p.Type != cdpinput.DispatchMouseEventTypeMouseWheel {
		p.Force = mousePressure
	}
	_, err := cdproto.Call(ctx, s, cdpinput.DispatchMouseEvent, p)
	return err
}

// releaseTimeout bounds each release of an interrupted sequence (a busy
// machine can take seconds to answer one input event).
const releaseTimeout = 5 * time.Second

// releaseCtx outlives the caller's context: a button or key left down
// after a cancelled sequence would stay held for every later input.
func releaseCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
}

// releaseButton lets go of a button the state says is held.
func (d *Plain) releaseButton(ctx context.Context, s *cdp.Session, b Button) {
	st := d.state(s)
	if st.buttons&buttonBit(b) == 0 {
		return
	}
	rctx, cancel := releaseCtx(ctx)
	defer cancel()
	buttons := st.buttons &^ buttonBit(b)
	d.setState(s, func(ps *pointerState) { ps.buttons = buttons })
	_ = d.mouse(rctx, s, cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMouseReleased, X: st.at.X, Y: st.at.Y, Button: mouseButton(b),
		Buttons: buttons, ClickCount: 1,
	})
}

// Move implements Driver.
func (d *Plain) Move(ctx context.Context, s *cdp.Session, to Point, mods Mods) error {
	return d.moveSteps(ctx, s, to, mods, 0)
}

func (d *Plain) moveSteps(ctx context.Context, s *cdp.Session, to Point, mods Mods, steps int) error {
	st := d.state(s)
	tm := d.timing()
	for i, p := range tm.Path(st.at, to, steps) {
		if err := tm.Before(ctx, Step{Kind: StepMove, At: p, Index: i}); err != nil {
			return err
		}
		btn := cdpinput.MouseButtonNone
		switch {
		case st.buttons&1 != 0:
			btn = cdpinput.MouseButtonLeft
		case st.buttons&2 != 0:
			btn = cdpinput.MouseButtonRight
		case st.buttons&4 != 0:
			btn = cdpinput.MouseButtonMiddle
		}
		if err := d.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
			Type: cdpinput.DispatchMouseEventTypeMouseMoved, X: p.X, Y: p.Y, Modifiers: int64(mods), Button: btn, Buttons: st.buttons,
		}); err != nil {
			return err
		}
		d.setState(s, func(ps *pointerState) { ps.at = p })
	}
	return nil
}

// Down implements Driver.
func (d *Plain) Down(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error {
	if count < 1 {
		count = 1
	}
	if err := d.timing().Before(ctx, Step{Kind: StepDown, At: at}); err != nil {
		return err
	}
	buttons := d.state(s).buttons | buttonBit(b)
	// Recorded before it is sent: a press in flight when the caller gives
	// up may still reach the page, and must be released.
	d.setState(s, func(ps *pointerState) { ps.at, ps.buttons = at, buttons })
	return d.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMousePressed, X: at.X, Y: at.Y, Modifiers: int64(mods), Button: mouseButton(b),
		Buttons: buttons, ClickCount: int64(count),
	})
}

// Up implements Driver.
func (d *Plain) Up(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error {
	if count < 1 {
		count = 1
	}
	if err := d.timing().Before(ctx, Step{Kind: StepUp, At: at}); err != nil {
		return err
	}
	buttons := d.state(s).buttons &^ buttonBit(b)
	// Recorded before it is sent: a release in flight when the caller gives
	// up (a dialog the release opened holds the call) still reaches the
	// page, and must not be sent again.
	d.setState(s, func(ps *pointerState) { ps.at, ps.buttons = at, buttons })
	return d.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
		Type: cdpinput.DispatchMouseEventTypeMouseReleased, X: at.X, Y: at.Y, Modifiers: int64(mods), Button: mouseButton(b),
		Buttons: buttons, ClickCount: int64(count),
	})
}

// Click implements Driver. A double click is press/release with click
// count 1 and then with click count 2, as a real mouse reports it.
func (d *Plain) Click(ctx context.Context, s *cdp.Session, t Target, o ClickOpts) error {
	if o.Button == "" {
		o.Button = Left
	}
	if o.Count < 1 {
		o.Count = 1
	}
	p := d.timing().ChoosePoint(t)
	if err := d.Move(ctx, s, p, o.Mods); err != nil {
		return err
	}
	for i := 1; i <= o.Count; i++ {
		if err := d.Down(ctx, s, p, o.Button, o.Mods, i); err != nil {
			d.releaseButton(ctx, s, o.Button)
			return err
		}
		if err := d.Up(ctx, s, p, o.Button, o.Mods, i); err != nil {
			d.releaseButton(ctx, s, o.Button)
			return err
		}
	}
	return nil
}

// Wheel implements Driver.
func (d *Plain) Wheel(ctx context.Context, s *cdp.Session, at Point, dx, dy float64) error {
	if d.state(s).at != at {
		if err := d.Move(ctx, s, at, 0); err != nil {
			return err
		}
	}
	if err := d.timing().Before(ctx, Step{Kind: StepWheel, At: at}); err != nil {
		return err
	}
	// Chrome needs both deltas on a wheel event, and the generated params
	// leave zero values out.
	return s.Call(ctx, cdpinput.DispatchMouseEvent.Method, wheelParams{
		Type: cdpinput.DispatchMouseEventTypeMouseWheel, X: at.X, Y: at.Y, DeltaX: dx, DeltaY: dy,
	}, nil)
}

type wheelParams struct {
	Type   cdpinput.DispatchMouseEventType `json:"type"`
	X      float64                         `json:"x"`
	Y      float64                         `json:"y"`
	DeltaX float64                         `json:"deltaX"`
	DeltaY float64                         `json:"deltaY"`
}

// keyParams builds the key event for a chord.
func (d *Plain) keyParams(c Chord, down bool) cdpinput.DispatchKeyEventParams {
	k := c.Key
	key, text := k.Key, k.Text
	if c.Mods&ModShift != 0 && k.ShiftKey != "" {
		key = k.ShiftKey
		text = k.ShiftText
	}
	// With Control, Alt or Meta held a key runs a shortcut and types nothing.
	if c.Mods&(ModCtrl|ModMeta|ModAlt) != 0 {
		text = ""
	}
	p := cdpinput.DispatchKeyEventParams{
		Modifiers: int64(c.Mods), Key: key, Code: k.Code, WindowsVirtualKeyCode: k.KeyCode,
		NativeVirtualKeyCode: nativeKeyCode(k), Location: k.Location,
	}
	if !down {
		p.Type = cdpinput.DispatchKeyEventTypeKeyUp
		return p
	}
	if text != "" {
		p.Type = cdpinput.DispatchKeyEventTypeKeyDown
		p.Text, p.UnmodifiedText = text, text
	} else {
		p.Type = cdpinput.DispatchKeyEventTypeRawKeyDown
	}
	p.Commands = EditCommands(c, d.platform())
	return p
}

// Key implements Driver. Modifier keys are pressed before the key and
// released after it, as a person would.
func (d *Plain) Key(ctx context.Context, s *cdp.Session, c Chord, kind KeyKind) (err error) {
	tm := d.timing()
	mods := []Mods{ModShift, ModCtrl, ModAlt, ModMeta}
	var held Mods
	// down lists the keys pressed and not yet released by this call.
	var down []Chord
	send := func(ch Chord, isDown bool) error {
		st := StepKeyUp
		if isDown {
			st = StepKeyDown
		}
		if err := tm.Before(ctx, Step{Kind: st}); err != nil {
			return err
		}
		// Recorded before it is sent: a press or release that is in flight
		// when the caller gives up may still reach the page.
		if isDown {
			down = append(down, ch)
		} else {
			for i := len(down) - 1; i >= 0; i-- {
				if down[i].Key.Code == ch.Key.Code {
					down = append(down[:i], down[i+1:]...)
					break
				}
			}
		}
		_, err := cdproto.Call(ctx, s, cdpinput.DispatchKeyEvent, d.keyParams(ch, isDown))
		return err
	}
	defer func() {
		if err == nil || len(down) == 0 {
			return
		}
		// Interrupted: release what this call pressed or was pressing,
		// last first, each on its own live context.
		for i := len(down) - 1; i >= 0; i-- {
			rctx, cancel := releaseCtx(ctx)
			_, _ = cdproto.Call(rctx, s, cdpinput.DispatchKeyEvent, d.keyParams(down[i], false))
			cancel()
		}
	}()
	isModKey := func(m Mods) bool { return c.Key.Key == modifierKeyName(m) }
	if kind == KeyPress || kind == KeyDown {
		for _, m := range mods {
			if c.Mods&m != 0 && !isModKey(m) {
				mk, _ := LookupKey(modifierKeyName(m))
				held |= m
				if err := send(Chord{Mods: held, Key: mk}, true); err != nil {
					return err
				}
			}
		}
		if err := send(c, true); err != nil {
			return err
		}
	}
	if kind == KeyPress || kind == KeyUp {
		if err := send(c, false); err != nil {
			return err
		}
		held = c.Mods
		for i := len(mods) - 1; i >= 0; i-- {
			m := mods[i]
			if c.Mods&m != 0 && !isModKey(m) {
				held &^= m
				mk, _ := LookupKey(modifierKeyName(m))
				if err := send(Chord{Mods: held, Key: mk}, false); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// InsertText implements Driver.
func (d *Plain) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	if text == "" {
		return nil
	}
	if err := d.timing().Before(ctx, Step{Kind: StepText}); err != nil {
		return err
	}
	_, err := cdproto.Call(ctx, s, cdpinput.InsertText, cdpinput.InsertTextParams{Text: text})
	return err
}

// TypeText implements Driver. Characters a US keyboard has are typed as key
// presses (with Shift where needed); others are inserted like an IME would.
func (d *Plain) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	for _, r := range text {
		if k, shift, ok := CharKey(r); ok {
			c := Chord{Key: k}
			if shift {
				c.Mods = ModShift
			}
			if err := d.Key(ctx, s, c, KeyPress); err != nil {
				return err
			}
			continue
		}
		if err := d.InsertText(ctx, s, string(r)); err != nil {
			return err
		}
	}
	return nil
}

// dragWait bounds how long Drag waits for the page to start an HTML drag.
const dragWait = 150 * time.Millisecond

// Drag implements Driver. Drags are intercepted while it runs: if the page
// starts an HTML drag-and-drop, the drop is delivered with drag events
// carrying the page's own drag data; otherwise the pointer simply moves
// with the button held.
func (d *Plain) Drag(ctx context.Context, s *cdp.Session, from, to Target, steps int) (DragResult, error) {
	if steps < 5 {
		steps = 5
	}
	tm := d.timing()
	a, b := tm.ChoosePoint(from), tm.ChoosePoint(to)
	sub := s.Listen(cdpinput.DragIntercepted.Method)
	defer sub.Close()
	if _, err := cdproto.Call(ctx, s, cdpinput.SetInterceptDrags, cdpinput.SetInterceptDragsParams{Enabled: true}); err != nil {
		return DragResult{}, err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = cdproto.Call(rctx, s, cdpinput.SetInterceptDrags, cdpinput.SetInterceptDragsParams{Enabled: false})
	}()
	if err := d.Move(ctx, s, a, 0); err != nil {
		return DragResult{}, err
	}
	if err := d.Down(ctx, s, a, Left, 0, 1); err != nil {
		d.releaseButton(ctx, s, Left)
		return DragResult{}, err
	}
	released := false
	defer func() {
		if !released {
			d.releaseButton(ctx, s, Left)
		}
	}()
	var data *cdpinput.DragData
	for i, p := range tm.Path(a, b, steps) {
		if err := tm.Before(ctx, Step{Kind: StepMove, At: p, Index: i}); err != nil {
			return DragResult{}, err
		}
		if err := d.mouse(ctx, s, cdpinput.DispatchMouseEventParams{
			Type: cdpinput.DispatchMouseEventTypeMouseMoved, X: p.X, Y: p.Y, Button: cdpinput.MouseButtonLeft, Buttons: 1,
		}); err != nil {
			return DragResult{}, err
		}
		d.setState(s, func(ps *pointerState) { ps.at = p })
		if data == nil {
			data = pollDrag(sub, 0)
		}
		if data == nil && i == 0 {
			// The page decides on dragstart, which runs on the first move.
			data = pollDrag(sub, dragWait)
		}
		if data != nil {
			break
		}
	}
	if data != nil {
		for _, typ := range []cdpinput.DispatchDragEventType{cdpinput.DispatchDragEventTypeDragEnter, cdpinput.DispatchDragEventTypeDragOver, cdpinput.DispatchDragEventTypeDrop} {
			if _, err := cdproto.Call(ctx, s, cdpinput.DispatchDragEvent, cdpinput.DispatchDragEventParams{
				Type: typ, X: b.X, Y: b.Y, Data: data,
			}); err != nil {
				return DragResult{HTML5: true}, err
			}
		}
	}
	if err := d.Up(ctx, s, b, Left, 0, 1); err != nil {
		return DragResult{HTML5: data != nil}, err
	}
	released = true
	return DragResult{HTML5: data != nil}, nil
}

func pollDrag(sub *cdp.Subscription, wait time.Duration) *cdpinput.DragData {
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	for {
		select {
		case raw, ok := <-sub.C():
			if !ok {
				return nil
			}
			var ev cdpinput.EventDragIntercepted
			if err := unmarshal(raw, &ev); err == nil && ev.Data != nil {
				return ev.Data
			}
		default:
			if timer == nil {
				return nil
			}
			select {
			case raw, ok := <-sub.C():
				if !ok {
					return nil
				}
				var ev cdpinput.EventDragIntercepted
				if err := unmarshal(raw, &ev); err == nil && ev.Data != nil {
					return ev.Data
				}
			case <-timer:
				return nil
			}
		}
	}
}

func unmarshal(raw []byte, out any) error {
	return jsonv2.Unmarshal(raw, out, jsonv2.AllowInvalidUTF8(true))
}
