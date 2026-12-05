package live

import (
	"context"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	cdproto "github.com/chromedp/cdproto/cdp"
	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
)

// MaxInsertBytes bounds the text of one paste or composition.
const MaxInsertBytes = 1 << 20

// maxKeyText bounds the text a single key event types.
const maxKeyText = 16

// MapPoint turns a position in the drawn frame (nx, ny in 0..1 of the image) into the page's
// CSS pixels, from the frame's own metadata: the image shows the viewport of DeviceWidth by
// DeviceHeight DIP, at the page's pinch-zoom PageScale, starting OffsetTop DIP down.
func MapPoint(m Meta, nx, ny float64) (x, y float64) {
	clamp := func(v float64) float64 {
		if math.IsNaN(v) {
			return 0
		}
		return min(max(v, 0), 1)
	}
	psf := m.PageScale
	if psf <= 0 {
		psf = 1
	}
	x = clamp(nx) * m.DeviceWidth / psf
	y = (clamp(ny)*m.DeviceHeight - m.OffsetTop) / psf
	return math.Max(x, 0), math.Max(y, 0)
}

// buttonBit is the "buttons" bit of a mouse button.
func buttonBit(b cdpinput.MouseButton) int64 {
	switch b {
	case cdpinput.MouseButtonLeft:
		return 1
	case cdpinput.MouseButtonRight:
		return 2
	case cdpinput.MouseButtonMiddle:
		return 4
	case cdpinput.MouseButtonBack:
		return 8
	case cdpinput.MouseButtonForward:
		return 16
	}
	return 0
}

func parseButton(s string) cdpinput.MouseButton {
	switch b := cdpinput.MouseButton(s); b {
	case cdpinput.MouseButtonLeft, cdpinput.MouseButtonRight, cdpinput.MouseButtonMiddle,
		cdpinput.MouseButtonBack, cdpinput.MouseButtonForward:
		return b
	}
	return cdpinput.MouseButtonNone
}

// heldKey is a key the controller pressed and has not released.
type heldKey struct {
	key, code string
	kc, loc   int64
}

// held tracks what the controller holds down on one tab, so it can be released when control
// ends however it ends.
type held struct {
	cs      *cdp.Session
	keys    map[string]heldKey // by code (or key when there is no code)
	buttons map[cdpinput.MouseButton]bool
	x, y    float64
}

func (h *held) buttonsMask() int64 {
	var m int64
	for b, down := range h.buttons {
		if down {
			m |= buttonBit(b)
		}
	}
	return m
}

// release sends key-up and button-up events for everything still held.
func (h *held) release(ctx context.Context) {
	if h == nil || h.cs == nil {
		return
	}
	for _, k := range h.keys {
		_, _ = cdproto.Call(ctx, h.cs, cdpinput.DispatchKeyEvent, cdpinput.DispatchKeyEventParams{
			Type: cdpinput.DispatchKeyEventTypeKeyUp, Key: k.key, Code: k.code,
			WindowsVirtualKeyCode: k.kc, NativeVirtualKeyCode: k.kc, Location: k.loc,
		})
	}
	for b, down := range h.buttons {
		if !down {
			continue
		}
		h.buttons[b] = false
		_, _ = cdproto.Call(ctx, h.cs, cdpinput.DispatchMouseEvent, cdpinput.DispatchMouseEventParams{
			Type: cdpinput.DispatchMouseEventTypeMouseReleased, X: h.x, Y: h.y, Button: b,
			Buttons: h.buttonsMask(), ClickCount: 1, PointerType: cdpinput.DispatchMouseEventPointerTypeMouse,
		})
	}
	h.keys = map[string]heldKey{}
	h.buttons = map[cdpinput.MouseButton]bool{}
}

func newHeld(cs *cdp.Session) *held {
	return &held{cs: cs, keys: map[string]heldKey{}, buttons: map[cdpinput.MouseButton]bool{}}
}

// errBadInput is a malformed input message.
var errBadInput = errors.New("live: malformed input")

// dispatchMouse sends one mouse message to the tab. m is the metadata of the frame the viewer
// pointed at.
func dispatchMouse(ctx context.Context, h *held, m Meta, msg inMsg) error {
	x, y := MapPoint(m, msg.NX, msg.NY)
	h.x, h.y = x, y
	p := cdpinput.DispatchMouseEventParams{X: x, Y: y, Modifiers: msg.Mods & 15,
		PointerType: cdpinput.DispatchMouseEventPointerTypeMouse}
	switch msg.E {
	case "move":
		p.Type = cdpinput.DispatchMouseEventTypeMouseMoved
		p.Button = cdpinput.MouseButtonNone
		for b, down := range h.buttons {
			if down {
				p.Button = b
				break
			}
		}
	case "down", "up":
		b := parseButton(msg.Button)
		if b == cdpinput.MouseButtonNone {
			return errBadInput
		}
		p.Button = b
		p.ClickCount = min(max(msg.Clicks, 1), 3)
		if msg.E == "down" {
			p.Type = cdpinput.DispatchMouseEventTypeMousePressed
			h.buttons[b] = true
		} else {
			p.Type = cdpinput.DispatchMouseEventTypeMouseReleased
			h.buttons[b] = false
		}
	case "wheel":
		p.Type = cdpinput.DispatchMouseEventTypeMouseWheel
		p.DeltaX = clampDelta(msg.DX)
		p.DeltaY = clampDelta(msg.DY)
	default:
		return errBadInput
	}
	p.Buttons = h.buttonsMask()
	_, err := cdproto.Call(ctx, h.cs, cdpinput.DispatchMouseEvent, p)
	return err
}

func clampDelta(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return min(max(v, -10000), 10000)
}

// keyParams builds the key event of a key message. A printable key without Control or Meta
// types its text; other keys go down as raw keys. On macOS, editing shortcuts carry the editor
// commands Chrome needs to act on them.
func keyParams(msg inMsg, platform input.Platform) (cdpinput.DispatchKeyEventParams, error) {
	if msg.Key == "" || len(msg.Key) > 32 || len(msg.Code) > 32 || utf8.RuneCountInString(msg.Text) > maxKeyText {
		return cdpinput.DispatchKeyEventParams{}, errBadInput
	}
	mods := msg.Mods & 15
	p := cdpinput.DispatchKeyEventParams{Key: msg.Key, Code: msg.Code, Modifiers: mods,
		WindowsVirtualKeyCode: msg.KC, NativeVirtualKeyCode: msg.KC, Location: min(max(msg.Loc, 0), 3)}
	if msg.Repeat {
		yes := true
		p.AutoRepeat = &yes
	}
	switch msg.E {
	case "down":
		if msg.Text != "" && mods&int64(input.ModCtrl|input.ModMeta) == 0 {
			p.Type = cdpinput.DispatchKeyEventTypeKeyDown
			p.Text, p.UnmodifiedText = msg.Text, msg.Text
		} else {
			p.Type = cdpinput.DispatchKeyEventTypeRawKeyDown
		}
		if msg.Code != "" {
			p.Commands = input.EditCommands(input.Chord{Mods: input.Mods(mods), Key: input.KeyDef{Code: msg.Code}}, platform)
		}
	case "up":
		p.Type = cdpinput.DispatchKeyEventTypeKeyUp
	default:
		return cdpinput.DispatchKeyEventParams{}, errBadInput
	}
	return p, nil
}

func dispatchKey(ctx context.Context, h *held, msg inMsg) error {
	p, err := keyParams(msg, input.HostPlatform)
	if err != nil {
		return err
	}
	id := msg.Code
	if id == "" {
		id = msg.Key
	}
	if msg.E == "down" {
		h.keys[id] = heldKey{key: msg.Key, code: msg.Code, kc: msg.KC, loc: p.Location}
	} else {
		delete(h.keys, id)
	}
	_, err = cdproto.Call(ctx, h.cs, cdpinput.DispatchKeyEvent, p)
	return err
}

func insertText(ctx context.Context, cs *cdp.Session, text string) error {
	if text == "" || len(text) > MaxInsertBytes || !utf8.ValidString(text) {
		return errBadInput
	}
	_, err := cdproto.Call(ctx, cs, cdpinput.InsertText, cdpinput.InsertTextParams{Text: text})
	return err
}

// navigate goes back, forward or reloads the tab.
func navigate(ctx context.Context, cs *cdp.Session, action string) error {
	switch action {
	case "reload":
		_, err := cdproto.Call(ctx, cs, page.Reload, page.ReloadParams{})
		return err
	case "back", "forward":
		hist, err := cdproto.Call(ctx, cs, page.GetNavigationHistory, cdproto.Empty{})
		if err != nil {
			return err
		}
		i := hist.CurrentIndex - 1
		if action == "forward" {
			i = hist.CurrentIndex + 1
		}
		if i < 0 || int(i) >= len(hist.Entries) || hist.Entries[i] == nil {
			return fmt.Errorf("live: nothing to go %s to", action)
		}
		_, err = cdproto.Call(ctx, cs, page.NavigateToHistoryEntry, page.NavigateToHistoryEntryParams{EntryID: hist.Entries[i].ID})
		return err
	}
	return errBadInput
}
