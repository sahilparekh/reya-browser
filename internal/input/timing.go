package input

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Mode is how human-like the input of a Human driver is.
type Mode string

// Input modes.
const (
	// ModeOff sends input exactly as Plain does: one move straight to the
	// target, separate press and release with no pause, text typed or
	// inserted at once.
	ModeOff Mode = "off"
	// ModeFast moves along curved paths, pauses briefly before pressing and
	// types at a quick typist's pace. A click costs a few hundred
	// milliseconds.
	ModeFast Mode = "fast"
	// ModeCareful is slower and noisier: longer hovers, slower typing with
	// the odd thinking pause and (where the caller allows) corrected typos,
	// and wheel scrolls that sometimes overshoot.
	ModeCareful Mode = "careful"
)

// DefaultMode is the mode of a Human driver that names none: realistic
// enough to look like a person, cheap enough that agents barely notice.
const DefaultMode = ModeFast

// ParseMode parses a mode name. "instant", "plain" and "none" mean off;
// "human" means careful; empty means DefaultMode.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return DefaultMode, nil
	case "off", "instant", "plain", "none":
		return ModeOff, nil
	case "fast":
		return ModeFast, nil
	case "careful", "human":
		return ModeCareful, nil
	}
	return "", fmt.Errorf("unknown input mode %q (want off, fast or careful)", s)
}

func (m Mode) resolve() Mode {
	switch m {
	case ModeOff, ModeFast, ModeCareful:
		return m
	}
	return DefaultMode
}

// profile is the timing table of one mode. Ranges are [min, max].
type profile struct {
	mode Mode

	// Pointer paths: Fitts's law MT = a + b·log2(D/W + 1).
	fittsA, fittsB     time.Duration
	frameMin, frameMax time.Duration // spacing of mouseMoved events
	overshootP         float64       // chance of overshooting a far target
	overshootMinDist   float64       // px; nearer targets are never overshot
	overshootMin       float64       // fraction of the distance
	overshootMax       float64
	correctMin         time.Duration // pause before correcting an overshoot
	correctMax         time.Duration
	tremor             float64 // px, standard deviation mid-path
	moveCap            time.Duration

	dwellMin, dwellMax       time.Duration // hover before a press
	holdMin, holdMax         time.Duration // press to release
	clickGapMin, clickGapMax time.Duration // release to the next press of a double click

	keyGapMin, keyGapMax   time.Duration // key up to the next key down
	punctExtra             time.Duration // after punctuation and spaces
	keyHoldMin, keyHoldMax time.Duration
	leadMin, leadMax       time.Duration // modifier down to key down, key up to modifier up
	thinkP                 float64
	thinkMin, thinkMax     time.Duration
	typoRate               float64
	noticeMin, noticeMax   time.Duration // a typo is noticed after this long
	imeMin, imeMax         time.Duration // pause before committing text with no key

	scrollMin, scrollMax time.Duration // one wheel gesture
	scrollOvershootP     float64
	wheelEventsMax       int // notches of a notched wheel per call

	typeBase, perChar time.Duration
	typeMax           time.Duration
}

const ms = time.Millisecond

var profiles = map[Mode]profile{
	ModeOff: {mode: ModeOff},
	ModeFast: {
		mode:   ModeFast,
		fittsA: 50 * ms, fittsB: 100 * ms, frameMin: 8 * ms, frameMax: 16 * ms,
		overshootP: 0.3, overshootMinDist: 300, overshootMin: 0.03, overshootMax: 0.08,
		correctMin: 30 * ms, correctMax: 80 * ms, tremor: 0.5, moveCap: 900 * ms,
		dwellMin: 80 * ms, dwellMax: 200 * ms, holdMin: 40 * ms, holdMax: 90 * ms,
		clickGapMin: 70 * ms, clickGapMax: 130 * ms,
		keyGapMin: 35 * ms, keyGapMax: 110 * ms, punctExtra: 40 * ms, keyHoldMin: 30 * ms, keyHoldMax: 80 * ms,
		leadMin: 30 * ms, leadMax: 80 * ms,
		noticeMin: 100 * ms, noticeMax: 250 * ms, imeMin: 60 * ms, imeMax: 150 * ms,
		scrollMin: 300 * ms, scrollMax: 800 * ms, wheelEventsMax: 60,
		typeBase: 300 * ms, perChar: 260 * ms, typeMax: 30 * time.Second,
	},
	ModeCareful: {
		mode:   ModeCareful,
		fittsA: 70 * ms, fittsB: 150 * ms, frameMin: 8 * ms, frameMax: 12 * ms,
		overshootP: 0.7, overshootMinDist: 200, overshootMin: 0.03, overshootMax: 0.12,
		correctMin: 60 * ms, correctMax: 140 * ms, tremor: 1.0, moveCap: 1600 * ms,
		dwellMin: 220 * ms, dwellMax: 450 * ms, holdMin: 50 * ms, holdMax: 150 * ms,
		clickGapMin: 90 * ms, clickGapMax: 160 * ms,
		keyGapMin: 80 * ms, keyGapMax: 220 * ms, punctExtra: 60 * ms, keyHoldMin: 60 * ms, keyHoldMax: 140 * ms,
		leadMin: 30 * ms, leadMax: 80 * ms,
		thinkP: 0.02, thinkMin: 300 * ms, thinkMax: 700 * ms, typoRate: 0.015,
		noticeMin: 100 * ms, noticeMax: 250 * ms, imeMin: 150 * ms, imeMax: 400 * ms,
		scrollMin: 500 * ms, scrollMax: 1500 * ms, scrollOvershootP: 0.15, wheelEventsMax: 90,
		typeBase: time.Second, perChar: 560 * ms, typeMax: 60 * time.Second,
	},
}

// Sensitive text (secrets, one-time codes) is typed at the fast pace in
// every humanized mode, without thinking pauses or typos, and never takes
// longer than this in total however long it is, so a slow persona never
// makes a login time out.
const (
	sensitivePerChar = 200 * ms
	sensitiveMax     = 4 * time.Second
)

// Speed factors outside this range are clamped: slower than half speed
// makes actions time out, faster than double looks like a machine.
const (
	minSpeed = 0.5
	maxSpeed = 2
)

func clampSpeed(f float64) float64 {
	switch {
	case f == 0:
		return 1
	case f < minSpeed:
		return minSpeed
	case f > maxSpeed:
		return maxSpeed
	}
	return f
}

// scaled returns the profile with every duration multiplied by speed.
func (p profile) scaled(speed float64) profile {
	if speed == 1 {
		return p
	}
	d := func(x *time.Duration) { *x = time.Duration(float64(*x) * speed) }
	for _, x := range []*time.Duration{
		&p.fittsA, &p.fittsB, &p.correctMin, &p.correctMax, &p.moveCap,
		&p.dwellMin, &p.dwellMax, &p.holdMin, &p.holdMax, &p.clickGapMin, &p.clickGapMax,
		&p.keyGapMin, &p.keyGapMax, &p.punctExtra, &p.keyHoldMin, &p.keyHoldMax, &p.leadMin, &p.leadMax,
		&p.thinkMin, &p.thinkMax, &p.noticeMin, &p.noticeMax, &p.imeMin, &p.imeMax,
		&p.scrollMin, &p.scrollMax, &p.typeBase, &p.perChar, &p.typeMax,
	} {
		d(x)
	}
	// Frames are the mouse's report rate, not the person's speed.
	return p
}

func profileFor(m Mode, speed float64) profile {
	return profiles[m.resolve()].scaled(clampSpeed(speed))
}

// Budget is the most time one action takes in a mode, waits included (the
// browser's own answer time is not). Humanized actions are planned to fit
// it: a plan that would run longer is compressed, never cut short. Callers
// use it to set deadlines; a context deadline shorter than the budget
// compresses the action further rather than letting it time out.
type Budget struct {
	// Move is one pointer move, overshoot and correction included.
	Move time.Duration
	// Dwell is the hover between arriving and pressing.
	Dwell time.Duration
	// Press is one press and release, with the pause before a repeated
	// press of a double click.
	Press time.Duration
	// ModKey is pressing and releasing one modifier key around a chord or
	// a modified click.
	ModKey time.Duration
	// Key is one key press with its hold and the pause since the previous
	// key, without modifiers.
	Key time.Duration
	// Wheel is one wheel gesture, overshoot and correction included.
	Wheel time.Duration
	// TypeBase and PerChar bound typing: TypeBase + n·PerChar, at most
	// TypeMax.
	TypeBase, PerChar, TypeMax time.Duration
	// SensitivePerChar and SensitiveMax bound typing sensitive text.
	SensitivePerChar, SensitiveMax time.Duration
}

// Budget returns the time budget of mode m at normal speed.
func (m Mode) Budget() Budget { return budgetOf(profileFor(m, 1)) }

func budgetOf(p profile) Budget {
	if p.mode == ModeOff {
		return Budget{}
	}
	return Budget{
		Move:             p.moveCap,
		Dwell:            p.dwellMax,
		Press:            p.holdMax + p.clickGapMax,
		ModKey:           2 * p.leadMax,
		Key:              p.keyGapMax + p.punctExtra + p.keyHoldMax,
		Wheel:            wheelCap(p),
		TypeBase:         p.typeBase,
		PerChar:          p.perChar,
		TypeMax:          p.typeMax,
		SensitivePerChar: sensitivePerChar,
		SensitiveMax:     sensitiveMax,
	}
}

// wheelCap is the longest one wheel gesture may take, overshoot included.
func wheelCap(p profile) time.Duration {
	if p.mode == ModeOff {
		return 0
	}
	return p.scrollMax + p.scrollMax/2 + p.dwellMax
}

// Click is the budget of a click: a move, the hover, count presses, and
// one press and release of each modifier held.
func (b Budget) Click(count int, mods Mods) time.Duration {
	if count < 1 {
		count = 1
	}
	return b.Move + b.Dwell + time.Duration(count)*b.Press + time.Duration(modCount(mods))*b.ModKey
}

// Chord is the budget of one key press with modifiers.
func (b Budget) Chord(mods Mods) time.Duration {
	return b.Key + time.Duration(modCount(mods))*b.ModKey
}

// Scroll is the budget of a wheel scroll, the move to its point included.
func (b Budget) Scroll() time.Duration { return b.Move + b.Wheel }

// Type is the budget of typing n characters.
func (b Budget) Type(n int, sensitive bool) time.Duration {
	if n <= 0 || b.PerChar == 0 {
		return 0
	}
	if sensitive {
		return min(b.TypeBase+time.Duration(n)*b.SensitivePerChar, b.SensitiveMax)
	}
	return min(b.TypeBase+time.Duration(n)*b.PerChar, b.TypeMax)
}

func modCount(m Mods) int {
	n := 0
	for _, b := range []Mods{ModAlt, ModCtrl, ModMeta, ModShift} {
		if m&b != 0 {
			n++
		}
	}
	return n
}

// Clock tells time and waits. Tests use a virtual clock so timed event
// streams are exact and instant.
type Clock interface {
	Now() time.Time
	// Sleep waits d, or returns ctx.Err() as soon as ctx ends.
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the wall clock.
var RealClock Clock = realClock{}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil || d <= 0 {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// CallOptions tune one call of a Human driver. They travel in the call's
// context (WithCallOptions), so the Driver interface stays the same and
// wrappers pass them through untouched.
type CallOptions struct {
	// Mode overrides the driver's mode for this call; empty keeps it.
	Mode Mode
	// Sensitive marks text that is a secret, a password or a one-time
	// code: it is never mistyped, never paused over, typed within a short
	// fixed budget, and its characters appear in no error or log.
	Sensitive bool
	// Typos lets a careful-mode call make and correct typing mistakes (a
	// neighbouring key, then Backspace, then the right key; never on the
	// last character). Off by default and to be left off for any field
	// that limits or reformats what is typed (maxlength, input masks,
	// one-time codes), a select's type-ahead, a date segment or a field
	// that acts on each key. Ignored for sensitive text.
	Typos bool
	// Checkpoint, if set, is called before each character typed (and
	// before inserted text). An error stops typing at once; keys held are
	// released and the error is returned. Callers that must re-check where
	// text is going (secret fills) use it, since humanized typing takes
	// long enough for the focus to move.
	Checkpoint func(ctx context.Context) error
	// Exact presses the target's Point as given. Without it Click aims
	// within a few pixels of that point (inside the quad and the
	// viewport). Set it when an agent asked for a position, or for a
	// point picked with Human.ClickPoint and checked by the caller.
	Exact bool
	// MoveTimeout, if set, bounds how long each pointer move of a humanized
	// path may go unanswered while no button is held (a hidden tab's input
	// is held by the browser): the call then ends with ErrMoveUnanswered.
	// Moves with a button held are always awaited.
	MoveTimeout time.Duration
}

type callOptsKey struct{}

// WithCallOptions returns ctx carrying o for the input calls made with it.
func WithCallOptions(ctx context.Context, o CallOptions) context.Context {
	return context.WithValue(ctx, callOptsKey{}, o)
}

// CallOptionsFrom returns the call options in ctx (zero if none).
func CallOptionsFrom(ctx context.Context) CallOptions {
	o, _ := ctx.Value(callOptsKey{}).(CallOptions)
	return o
}
