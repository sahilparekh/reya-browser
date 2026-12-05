package input

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	cdproto "github.com/chromedp/cdproto/cdp"
	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// shiftRight is the right-hand Shift key. It is not a key name of its own
// (ParseChord's "Shift" is the left one); typing uses it for characters on
// the left half of the keyboard, as touch typists do.
var shiftRight = KeyDef{Key: "Shift", Code: "ShiftRight", KeyCode: 16, Location: 2}

// finger says which hand (-1 left, 1 right, 0 thumb) and finger (1 index
// to 4 little) presses a key on a US layout. Typing rhythm depends on it:
// keys on alternate hands follow each other quickly, the same finger on
// two keys slowly.
type finger struct{ hand, n int8 }

var fingers = map[string]finger{}

func init() {
	rows := []struct {
		hand  int8
		codes string
	}{
		// Left hand, by finger: little, ring, middle, index (two columns).
		{-1, "Backquote Digit1 KeyQ KeyA KeyZ|Digit2 KeyW KeyS KeyX|Digit3 KeyE KeyD KeyC|Digit4 Digit5 KeyR KeyT KeyF KeyG KeyV KeyB"},
		// Right hand: index (two columns), middle, ring, little.
		{1, "Digit6 Digit7 KeyY KeyU KeyH KeyJ KeyN KeyM|Digit8 KeyI KeyK Comma|Digit9 KeyO KeyL Period|Digit0 Minus Equal KeyP BracketLeft BracketRight Backslash Semicolon Quote Slash Enter Backspace"},
	}
	for _, r := range rows {
		groups := strings.Split(r.codes, "|")
		for i, g := range groups {
			n := int8(i + 1) // right hand: index first
			if r.hand < 0 {
				n = int8(4 - i) // left hand listed little first
			}
			for _, c := range strings.Fields(g) {
				fingers[c] = finger{r.hand, n}
			}
		}
	}
	fingers["Space"] = finger{0, 0}
	fingers["Tab"] = finger{-1, 4}
}

// digraph scales the pause between two keys by how they are reached.
func digraph(prev, cur string) float64 {
	if prev == "" {
		return 1
	}
	if prev == cur {
		return 0.85 // a repeated letter is one quick double tap
	}
	a, okA := fingers[prev]
	b, okB := fingers[cur]
	switch {
	case !okA || !okB:
		return 1
	case a.hand == 0 || b.hand == 0:
		return 0.95
	case a.hand != b.hand:
		return 0.8
	case a.n == b.n:
		return 1.3
	}
	return 1
}

// neighbours maps a letter to the letters next to it on a US layout, the
// keys a slipping finger hits.
var neighbours = map[rune][]rune{}

func init() {
	rows := []string{"qwertyuiop", "asdfghjkl", "zxcvbnm"}
	at := func(r, c int) (rune, bool) {
		if r < 0 || r >= len(rows) || c < 0 || c >= len(rows[r]) {
			return 0, false
		}
		return rune(rows[r][c]), true
	}
	for r, row := range rows {
		for c, ch := range row {
			// Rows are staggered: the row below is shifted half a key right.
			for _, d := range [][2]int{{0, -1}, {0, 1}, {-1, 0}, {-1, 1}, {1, -1}, {1, 0}} {
				if n, ok := at(r+d[0], c+d[1]); ok {
					neighbours[ch] = append(neighbours[ch], n)
				}
			}
		}
	}
}

type strokeKind uint8

const (
	strokeKey  strokeKind = iota // a key press typing a character, or Backspace
	strokeText                   // text with no key, committed like an IME
)

// stroke is one planned key press (or text commit) and its timing. It
// holds what is typed, so it never prints it: plans of sensitive text may
// end up in a debug print by mistake.
type stroke struct {
	kind  strokeKind
	key   KeyDef
	shift bool
	text  string
	// wait is the pause before the stroke starts (before Shift goes down
	// if the stroke presses it).
	wait time.Duration
	// pressShift/lead: Shift goes down lead before the key.
	pressShift bool
	shiftKey   KeyDef
	lead       time.Duration
	hold       time.Duration
	// releaseShift/trail: Shift comes up trail after the key.
	releaseShift bool
	trail        time.Duration
	// mistake marks a wrong key or the Backspace that corrects it.
	mistake bool
}

// Format prints the stroke without what it types, whatever the verb
// (%v, %+v, %#v, %s, %q): plans of sensitive text may end up in a debug
// print by mistake.
func (s stroke) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// Format prints the unit without what it types, whatever the verb.
func (u unit) Format(f fmt.State, _ rune) {
	switch {
	case u.isText:
		_, _ = io.WriteString(f, "text")
	case u.mistake:
		_, _ = io.WriteString(f, "key (mistake)")
	default:
		_, _ = io.WriteString(f, "key")
	}
}

// String describes the stroke without what it types.
func (s stroke) String() string {
	if s.kind == strokeText {
		return "text"
	}
	if s.mistake {
		return "key (mistake)"
	}
	return "key"
}

// span is the planned time of the stroke from its start to its last event.
func (s stroke) span() time.Duration { return s.wait + s.lead + s.hold + s.trail }

// unit is one thing to type before timing: a key or a run of text.
type unit struct {
	key     KeyDef
	shift   bool
	r       rune
	text    string
	isText  bool
	mistake bool
	notice  bool // the first Backspace of a correction: pause to notice
}

func (u unit) isLetter() bool { return !u.isText && unicode.IsLetter(u.r) && u.r < unicode.MaxASCII }

func keyUnit(r rune) (unit, bool) {
	k, shift, ok := CharKey(r)
	return unit{key: k, shift: shift, r: r}, ok
}

// backspaceUnit is the key that corrects a mistake. (A function: the key
// table is filled by an init function, after package variables.)
func backspaceUnit() unit {
	k, _ := LookupKey("Backspace")
	return unit{key: k, mistake: true}
}

// units splits text into key presses, and runs of characters a US
// keyboard cannot type, which are committed as text.
func units(text string) []unit {
	var out []unit
	for _, r := range text {
		if u, ok := keyUnit(r); ok {
			out = append(out, u)
			continue
		}
		if n := len(out); n > 0 && out[n-1].isText {
			out[n-1].text += string(r)
			continue
		}
		out = append(out, unit{isText: true, text: string(r)})
	}
	return out
}

// withTypos inserts mistakes at rate per letter: a neighbouring key is
// hit instead, noticed, erased with Backspace and the right letter typed.
// Only that kind of slip is made, and never on the last character: the
// wrong key replaces the right one rather than adding to it, so the field
// never holds more characters than the text up to there, and the text
// typed after all the Backspaces is exactly the input. Slips that type an
// extra character first (a doubled letter, a transposition) could be
// dropped by a full field while their Backspace still erases a good one.
//
// Callers must still leave typos off for fields that limit or reformat
// what is typed (maxlength, input masks, type-ahead, one-time codes).
func withTypos(r *RNG, us []unit, rate float64) []unit {
	if rate <= 0 || len(us) < 3 {
		return us
	}
	out := make([]unit, 0, len(us))
	for i, u := range us {
		if i == len(us)-1 || !u.isLetter() || !r.Bool(rate) {
			out = append(out, u)
			continue
		}
		ns := neighbours[unicode.ToLower(u.r)]
		if len(ns) == 0 {
			out = append(out, u)
			continue
		}
		n := ns[r.Intn(len(ns))]
		if unicode.IsUpper(u.r) {
			n = unicode.ToUpper(n)
		}
		wrong, _ := keyUnit(n)
		wrong.mistake = true
		fix := backspaceUnit()
		fix.notice = true
		out = append(out, wrong, fix, u)
	}
	return out
}

// isPause reports whether a person pauses a little after typing r.
func isPause(r rune) bool { return r == ' ' || unicode.IsPunct(r) || r == '\n' || r == '\r' }

// planType plans typing text. Sensitive text gets the fast pace, no
// thinking pauses and no mistakes; typos are made only when allowed. The
// plan fits the mode's typing budget.
func planType(r *RNG, p profile, text string, sensitive, typos bool) []stroke {
	n := len([]rune(text))
	budget := budgetOf(p).Type(n, sensitive)
	if sensitive {
		fast := profileFor(ModeFast, 1)
		p.keyGapMin, p.keyGapMax, p.punctExtra = fast.keyGapMin, fast.keyGapMax, fast.punctExtra
		p.keyHoldMin, p.keyHoldMax = fast.keyHoldMin, fast.keyHoldMax
		p.leadMin, p.leadMax, p.imeMin, p.imeMax = fast.leadMin, fast.leadMax, fast.imeMin, fast.imeMax
		p.thinkP = 0
	}
	us := units(text)
	if typos && !sensitive {
		us = withTypos(r, us, p.typoRate)
	}
	tri := func(a, b time.Duration) time.Duration { return time.Duration(r.Tri(float64(a), float64(b))) }
	out := make([]stroke, 0, len(us))
	var prevCode string
	var prevRune rune
	shiftHeld := false
	for i, u := range us {
		var st stroke
		st.mistake = u.mistake
		switch {
		case u.isText:
			st.kind, st.text = strokeText, u.text
			st.wait = tri(p.imeMin, p.imeMax)
		default:
			st.kind, st.key, st.shift = strokeKey, u.key, u.shift
			switch {
			case u.notice:
				st.wait = tri(p.noticeMin, p.noticeMax)
			case i > 0 && us[i-1].key.Code == "Backspace" && u.key.Code == "Backspace":
				st.wait = time.Duration(float64(tri(p.keyGapMin, p.keyGapMax)) * 0.7)
			default:
				st.wait = time.Duration(float64(tri(p.keyGapMin, p.keyGapMax)) * digraph(prevCode, u.key.Code))
				if i > 0 && isPause(prevRune) {
					st.wait += tri(p.punctExtra/2, p.punctExtra*3/2)
				}
				if i > 0 && r.Bool(p.thinkP) {
					st.wait += tri(p.thinkMin, p.thinkMax)
				}
			}
			st.hold = tri(p.keyHoldMin, p.keyHoldMax)
			if st.shift && !shiftHeld {
				st.pressShift = true
				st.lead = tri(p.leadMin, p.leadMax)
				st.shiftKey = shiftFor(u.key)
				shiftHeld = true
			}
			prevCode = u.key.Code
		}
		if i == 0 {
			// The first key follows the previous input after a typist's
			// gap; the executor counts time already gone since then.
			st.wait = tri(p.keyGapMin, p.keyGapMax)
		}
		if st.shift {
			next := i + 1
			if next >= len(us) || us[next].isText || !us[next].shift {
				st.releaseShift = true
				st.trail = tri(p.leadMin, p.leadMax)
				shiftHeld = false
			}
		}
		prevRune = u.r
		if u.isText {
			prevRune = 0
		}
		out = append(out, st)
	}
	// Fit the budget: compress every pause alike rather than cut any.
	var total time.Duration
	for _, st := range out {
		total += st.span()
	}
	if budget > 0 && total > budget {
		k := float64(budget) / float64(total)
		sc := func(d *time.Duration) { *d = time.Duration(float64(*d) * k) }
		for i := range out {
			sc(&out[i].wait)
			sc(&out[i].lead)
			sc(&out[i].hold)
			sc(&out[i].trail)
		}
	}
	return out
}

// shiftFor returns the Shift key the other hand presses for k.
func shiftFor(k KeyDef) KeyDef {
	if f, ok := fingers[k.Code]; ok && f.hand < 0 {
		return shiftRight
	}
	sl, _ := LookupKey("Shift")
	return sl
}

// sendKey sends one key event of a chord.
func (h *Human) sendKey(ctx context.Context, s *cdp.Session, c Chord, down bool) error {
	_, err := cdproto.Call(ctx, s, cdpinput.DispatchKeyEvent, h.base.keyParams(c, down))
	return err
}

// TypeText implements Driver: characters a US keyboard has are typed key
// by key with a typist's rhythm and Shift pressed around them; others are
// committed as text after a pause. Each call types exactly its text and
// returns, so a caller can check where text is going between pieces (and,
// with CallOptions.Checkpoint, between characters).
func (h *Human) TypeText(ctx context.Context, s *cdp.Session, text string) (err error) {
	co, p := h.call(ctx)
	if p.mode == ModeOff {
		if co.Checkpoint == nil {
			return h.base.TypeText(ctx, s, text)
		}
		// One character at a time, each after the checkpoint: Plain types
		// a character as one key press (releasing what it pressed if
		// interrupted) or one insertion, so nothing is held in between.
		for _, r := range text {
			if err := co.Checkpoint(ctx); err != nil {
				return err
			}
			if err := h.base.TypeText(ctx, s, string(r)); err != nil {
				return err
			}
		}
		return nil
	}
	if text == "" {
		return nil
	}
	tb := h.tab(ctx, s)
	var plan []stroke
	tb.draw(func(r *RNG) { plan = planType(r, p, text, co.Sensitive, co.Typos) })
	return h.typeStrokes(ctx, s, tb, plan, co)
}

func (h *Human) typeStrokes(ctx context.Context, s *cdp.Session, tb *tab, plan []stroke, co CallOptions) (err error) {
	var total time.Duration
	for _, st := range plan {
		total += st.span()
	}
	run := h.newRunner(ctx, total)
	// The first stroke's pause counts from the last input already sent.
	lastInput, _, _ := tb.times()
	if !lastInput.IsZero() && len(plan) > 0 {
		gone := run.start.Sub(lastInput)
		run.start = run.start.Add(-min(max(gone, 0), plan[0].wait))
	}
	var down []Chord
	defer func() {
		if err != nil {
			h.releaseKeys(ctx, s, down)
		}
		now := h.clock().Now()
		tb.mark(func(tb *tab) { tb.lastInput = now })
	}()
	var shiftKey KeyDef
	var t time.Duration
	send := func(c Chord, isDown bool) error {
		// Recorded before it is sent: an event in flight when the caller
		// gives up may still reach the page.
		if isDown {
			down = append(down, c)
		} else {
			down = dropKey(down, c.Key.Code)
		}
		return h.sendKey(ctx, s, c, isDown)
	}
	for _, st := range plan {
		t += st.wait
		if err := run.at(t); err != nil {
			return err
		}
		if co.Checkpoint != nil {
			if err := co.Checkpoint(ctx); err != nil {
				return err
			}
		}
		if st.kind == strokeText {
			if _, err := cdproto.Call(ctx, s, cdpinput.InsertText, cdpinput.InsertTextParams{Text: st.text}); err != nil {
				return err
			}
			continue
		}
		var mods Mods
		if st.shift {
			mods = ModShift
		}
		if st.pressShift {
			shiftKey = st.shiftKey
			if err := send(Chord{Mods: ModShift, Key: shiftKey}, true); err != nil {
				return err
			}
			t += st.lead
			if err := run.at(t); err != nil {
				return err
			}
		}
		c := Chord{Mods: mods, Key: st.key}
		if err := send(c, true); err != nil {
			return err
		}
		t += st.hold
		if err := run.at(t); err != nil {
			return err
		}
		if err := send(c, false); err != nil {
			return err
		}
		if st.releaseShift {
			t += st.trail
			if err := run.at(t); err != nil {
				return err
			}
			if err := send(Chord{Key: shiftKey}, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// InsertText implements Driver: the text is committed in one input event
// after a short pause, as an input method commits a word.
func (h *Human) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	co, p := h.call(ctx)
	if co.Checkpoint != nil {
		if err := co.Checkpoint(ctx); err != nil {
			return err
		}
	}
	if p.mode == ModeOff || text == "" {
		return h.base.InsertText(ctx, s, text)
	}
	tb := h.tab(ctx, s)
	var wait time.Duration
	tb.draw(func(r *RNG) { wait = time.Duration(r.Tri(float64(p.imeMin), float64(p.imeMax))) })
	lastInput, _, _ := tb.times()
	if lastInput.IsZero() {
		lastInput = h.clock().Now()
	}
	if err := h.waitSince(ctx, lastInput, wait); err != nil {
		return err
	}
	if co.Checkpoint != nil {
		if err := co.Checkpoint(ctx); err != nil {
			return err
		}
	}
	err := h.base.InsertText(ctx, s, text)
	now := h.clock().Now()
	tb.mark(func(tb *tab) { tb.lastInput = now })
	return err
}

// Key implements Driver with Plain's key press (which releases what it
// pressed when interrupted) paced like a person: a typist's gap since the
// previous input, modifiers pressed a moment before the key and released a
// moment after it, and a human hold.
func (h *Human) Key(ctx context.Context, s *cdp.Session, c Chord, kind KeyKind) error {
	_, p := h.call(ctx)
	if p.mode == ModeOff {
		return h.base.Key(ctx, s, c, kind)
	}
	tb := h.tab(ctx, s)
	kt := &keyTiming{h: h, tb: tb, p: p}
	d := &Plain{Timing: kt, Platform: h.o.Platform, share: h.base}
	err := d.Key(ctx, s, c, kind)
	now := h.clock().Now()
	tb.mark(func(tb *tab) { tb.lastInput = now })
	return err
}

// keyTiming paces Plain.Key.
type keyTiming struct {
	NoTiming
	h          *Human
	tb         *tab
	p          profile
	downs, ups int
}

func (k *keyTiming) Before(ctx context.Context, st Step) error {
	tri := func(a, b time.Duration) (d time.Duration) {
		k.tb.draw(func(r *RNG) { d = time.Duration(r.Tri(float64(a), float64(b))) })
		return d
	}
	var wait time.Duration
	switch st.Kind {
	case StepKeyDown:
		if k.downs == 0 && k.ups == 0 {
			lastInput, _, _ := k.tb.times()
			k.downs++
			return k.h.waitSince(ctx, lastInput, tri(k.p.keyGapMin, k.p.keyGapMax))
		}
		k.downs++
		wait = tri(k.p.leadMin, k.p.leadMax)
	case StepKeyUp:
		if k.ups == 0 && k.downs > 0 {
			wait = tri(k.p.keyHoldMin, k.p.keyHoldMax)
		} else {
			wait = tri(k.p.leadMin, k.p.leadMax)
		}
		k.ups++
	default:
		return ctx.Err()
	}
	clk := k.h.clock()
	return clk.Sleep(ctx, time.Duration(float64(wait)*deadlineScale(ctx, wait)))
}
