package page

import (
	"context"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/input"
)

// jsHidden reports whether the document is hidden (a background tab).
const jsHidden = `function(){return document.visibilityState==='hidden'}`

// frontDriver brings the tab to the front before input: a hidden tab
// produces no frames, so the browser holds input events until they time
// out, and pages can tell input to a hidden tab is not a person's.
type frontDriver struct {
	input.Driver
	p *Page
}

func (d frontDriver) front(ctx context.Context) error { return d.p.front(ctx) }

// front brings a hidden tab to the front. Actions call it before they
// measure the page too: activating a tab can resize its viewport.
func (p *Page) front(ctx context.Context) error {
	var hidden bool
	if err := p.o.Worlds.CallValue(ctx, p.s, "", jsHidden, nil, &hidden); err != nil || !hidden {
		return nil //nolint:nilerr // between documents: send the input anyway
	}
	if p.o.NoActivate {
		return action.TabHidden(p.o.Tab)
	}
	if _, err := cdproto.Call(ctx, p.s, page.BringToFront, cdproto.Empty{}); err != nil {
		return err
	}
	p.mu.Lock()
	p.activated = true
	p.mu.Unlock()
	return nil
}

func (d frontDriver) Move(ctx context.Context, s *cdp.Session, to input.Point, mods input.Mods) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Move(ctx, s, to, mods)
}

func (d frontDriver) Click(ctx context.Context, s *cdp.Session, t input.Target, o input.ClickOpts) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Click(ctx, s, t, o)
}

func (d frontDriver) Down(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Down(ctx, s, at, b, mods, count)
}

func (d frontDriver) Up(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Up(ctx, s, at, b, mods, count)
}

func (d frontDriver) Wheel(ctx context.Context, s *cdp.Session, at input.Point, dx, dy float64) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Wheel(ctx, s, at, dx, dy)
}

func (d frontDriver) Key(ctx context.Context, s *cdp.Session, c input.Chord, kind input.KeyKind) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.Key(ctx, s, c, kind)
}

func (d frontDriver) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.InsertText(ctx, s, text)
}

func (d frontDriver) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	if err := d.front(ctx); err != nil {
		return err
	}
	return d.Driver.TypeText(ctx, s, text)
}

func (d frontDriver) Drag(ctx context.Context, s *cdp.Session, from, to input.Target, steps int) (input.DragResult, error) {
	if err := d.front(ctx); err != nil {
		return input.DragResult{}, err
	}
	return d.Driver.Drag(ctx, s, from, to, steps)
}
