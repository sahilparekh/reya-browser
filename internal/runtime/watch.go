package runtime

import (
	"context"
	"sync/atomic"

	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/input"
)

// watchDriver counts the input a page engine starts to send, so that an action interrupted by a
// dialog or a closed tab is reported as done only when it had already acted.
type watchDriver struct {
	input.Driver
	n *atomic.Uint64
}

func (w watchDriver) Move(ctx context.Context, s *cdp.Session, to input.Point, mods input.Mods) error {
	w.n.Add(1)
	return w.Driver.Move(ctx, s, to, mods)
}

func (w watchDriver) Click(ctx context.Context, s *cdp.Session, t input.Target, o input.ClickOpts) error {
	w.n.Add(1)
	return w.Driver.Click(ctx, s, t, o)
}

func (w watchDriver) Down(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	w.n.Add(1)
	return w.Driver.Down(ctx, s, at, b, mods, count)
}

func (w watchDriver) Up(ctx context.Context, s *cdp.Session, at input.Point, b input.Button, mods input.Mods, count int) error {
	w.n.Add(1)
	return w.Driver.Up(ctx, s, at, b, mods, count)
}

func (w watchDriver) Wheel(ctx context.Context, s *cdp.Session, at input.Point, dx, dy float64) error {
	w.n.Add(1)
	return w.Driver.Wheel(ctx, s, at, dx, dy)
}

func (w watchDriver) Key(ctx context.Context, s *cdp.Session, c input.Chord, kind input.KeyKind) error {
	w.n.Add(1)
	return w.Driver.Key(ctx, s, c, kind)
}

func (w watchDriver) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	w.n.Add(1)
	return w.Driver.InsertText(ctx, s, text)
}

func (w watchDriver) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	w.n.Add(1)
	return w.Driver.TypeText(ctx, s, text)
}

func (w watchDriver) Drag(ctx context.Context, s *cdp.Session, from, to input.Target, steps int) (input.DragResult, error) {
	w.n.Add(1)
	return w.Driver.Drag(ctx, s, from, to, steps)
}
