// Package input dispatches trusted mouse and keyboard input to a page through
// the CDP Input domain.
//
// Driver is the seam for input styles: Plain sends events directly, with a
// pluggable Timing that decides pauses and pointer paths; Human sends input
// that looks like a person's (a cursor per tab moving on curved paths,
// typing rhythm, wheel gestures), seeded so its event stream is
// reproducible, with Plain's behaviour as its "off" mode. Per-call options
// (mode, sensitive text, a typing checkpoint) travel in the context; see
// WithCallOptions.
// All coordinates are CSS pixels in the top-level page's viewport, and every
// event goes to the page target's session (input routing is per page; the
// browser forwards it to cross-site frames itself).
package input

import (
	"context"
	"math"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Point is a position in CSS pixels relative to the top-level viewport.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Quad is four corners (x1,y1 … x4,y4) of an element's box in viewport
// coordinates.
type Quad [8]float64

// Center returns the centroid of the quad.
func (q Quad) Center() Point {
	return Point{(q[0] + q[2] + q[4] + q[6]) / 4, (q[1] + q[3] + q[5] + q[7]) / 4}
}

// Area returns the quad's area (shoelace formula).
func (q Quad) Area() float64 {
	a := 0.0
	for i := 0; i < 4; i++ {
		j := (i + 1) % 4
		a += q[2*i]*q[2*j+1] - q[2*j]*q[2*i+1]
	}
	return math.Abs(a) / 2
}

// Bounds returns the axis-aligned box of the quad.
func (q Quad) Bounds() (x, y, w, h float64) {
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for i := 0; i < 4; i++ {
		minX, maxX = math.Min(minX, q[2*i]), math.Max(maxX, q[2*i])
		minY, maxY = math.Min(minY, q[2*i+1]), math.Max(maxY, q[2*i+1])
	}
	return minX, minY, maxX - minX, maxY - minY
}

// Translate returns the quad moved by dx, dy.
func (q Quad) Translate(dx, dy float64) Quad {
	for i := 0; i < 4; i++ {
		q[2*i] += dx
		q[2*i+1] += dy
	}
	return q
}

// Target is where a pointer action lands: the element's quad and the point
// chosen inside it. A driver may pick another point inside Quad.
type Target struct {
	Quad  Quad
	Point Point
}

// Button is a mouse button: "left", "right" or "middle".
type Button string

// Mouse buttons.
const (
	Left   Button = "left"
	Right  Button = "right"
	Middle Button = "middle"
)

// ClickOpts configures Click.
type ClickOpts struct {
	Button Button
	// Count is 1 for a click, 2 for a double click, 3 for a triple click.
	Count int
	Mods  Mods
}

// KeyKind says which half of a key press to send.
type KeyKind int

// Key event kinds.
const (
	KeyPress KeyKind = iota // down then up
	KeyDown
	KeyUp
)

// DragResult reports how a drag was carried out.
type DragResult struct {
	// HTML5 is true when the page started an HTML drag-and-drop and the
	// drop was delivered with drag events; false for a plain pointer drag.
	HTML5 bool
}

// Driver sends input to a page. s is the page target's session.
type Driver interface {
	// Move moves the pointer to a point.
	Move(ctx context.Context, s *cdp.Session, to Point, mods Mods) error
	// Click moves to the target and clicks it Count times.
	Click(ctx context.Context, s *cdp.Session, t Target, o ClickOpts) error
	// Down presses a button at a point.
	Down(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error
	// Up releases a button at a point.
	Up(ctx context.Context, s *cdp.Session, at Point, b Button, mods Mods, count int) error
	// Wheel scrolls by dx, dy CSS pixels with the pointer at a point.
	Wheel(ctx context.Context, s *cdp.Session, at Point, dx, dy float64) error
	// Key sends a chord (down, up, or both).
	Key(ctx context.Context, s *cdp.Session, c Chord, kind KeyKind) error
	// InsertText inserts text in one input event, as an IME would.
	InsertText(ctx context.Context, s *cdp.Session, text string) error
	// TypeText types text one key at a time.
	TypeText(ctx context.Context, s *cdp.Session, text string) error
	// Drag presses on from, moves to to in steps, and releases.
	Drag(ctx context.Context, s *cdp.Session, from, to Target, steps int) (DragResult, error)
}

// StepKind names a low-level input event, for Timing.
type StepKind int

// Step kinds.
const (
	StepMove StepKind = iota
	StepDown
	StepUp
	StepWheel
	StepKeyDown
	StepKeyUp
	StepText
)

// Step describes the next low-level event, for Timing.
type Step struct {
	Kind StepKind
	At   Point
	// Index counts steps within one action (0 for the first).
	Index int
}

// Timing decides pauses between events and the path of pointer moves. Plain
// asks it before every event; the default sends everything at once along a
// straight line.
type Timing interface {
	// Before is called before each event and may wait (honoring ctx).
	Before(ctx context.Context, st Step) error
	// Path returns the points a pointer passes from from to to, ending with
	// to. steps is the caller's minimum (0 means "your choice").
	Path(from, to Point, steps int) []Point
	// ChoosePoint picks the point to click inside a target.
	ChoosePoint(t Target) Point
}

// NoTiming sends events immediately, moves in straight lines and clicks the
// point the caller chose.
type NoTiming struct{}

// Before implements Timing.
func (NoTiming) Before(ctx context.Context, _ Step) error { return ctx.Err() }

// Path implements Timing.
func (NoTiming) Path(from, to Point, steps int) []Point {
	if steps <= 1 {
		return []Point{to}
	}
	out := make([]Point, steps)
	for i := 1; i <= steps; i++ {
		f := float64(i) / float64(steps)
		out[i-1] = Point{from.X + (to.X-from.X)*f, from.Y + (to.Y-from.Y)*f}
	}
	return out
}

// ChoosePoint implements Timing.
func (NoTiming) ChoosePoint(t Target) Point { return t.Point }
