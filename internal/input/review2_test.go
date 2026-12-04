package input

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

// typedMax replays key and text events into a field that holds at most
// max characters, the way a text input with maxlength does.
func typedMax(evs []ev, max int) string {
	var out []rune
	add := func(rs []rune) {
		for _, r := range rs {
			if len(out) < max {
				out = append(out, r)
			}
		}
	}
	for _, e := range evs {
		switch {
		case e.Method == "Input.insertText":
			add([]rune(e.Text))
		case e.Method == "Input.dispatchKeyEvent" && e.Type == "keyDown" && e.Text != "":
			add([]rune(e.Text))
		case e.Method == "Input.dispatchKeyEvent" && e.Type == "rawKeyDown" && e.Code == "Backspace":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		}
	}
	return string(out)
}

// In off mode too the checkpoint runs before each character: a page that
// moves focus after the first character must not get the rest of a secret
// typed wherever focus went.
func TestReviewOffModeCheckpointEachChar(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeOff, 1, "linux")
	calls := 0
	moved := errors.New("focus moved")
	ctx := WithCallOptions(tctx(t), CallOptions{Sensitive: true, Checkpoint: func(context.Context) error {
		calls++
		if calls > 1 {
			return moved
		}
		return nil
	}})
	err := h.TypeText(ctx, rg.s, "hunter22")
	if n := len([]rune(typed(rg.events()))); n > 1 || !errors.Is(err, moved) {
		t.Fatalf("checkpoint ran %d time(s); %d characters typed after it should have stopped typing (err %v)", calls, n, err)
	}
}

// The click lands within a few pixels of the point the caller checked,
// even when that point is in the box's outer margin or most of the box is
// off-screen: never re-centred, never off-screen.
func TestReviewClickJitterStaysOnVisiblePart(t *testing.T) {
	cases := []struct {
		name string
		tg   Target
	}{
		// 1000 px wide, its right 200 px on screen; the checked point is in
		// the visible part, inside the box's outer margin.
		{"point in margin", box(-800, 100, 1000, 40)},
		// Its right 400 px on screen; the checked point is inside the
		// inner box, 150 px from the viewport edge.
		{"point inside", box(-600, 100, 1000, 40)},
	}
	cases[0].tg.Point = Point{100, 120}
	cases[1].tg.Point = Point{150, 120}
	rg := newRig(t)
	for _, c := range cases {
		off := 0
		const n = 100
		for seed := range uint64(n) {
			rg.reset()
			h := rg.human(ModeFast, seed, "linux")
			if err := h.Click(tctx(t), rg.s, c.tg, ClickOpts{}); err != nil {
				t.Fatal(err)
			}
			for _, e := range ofType(rg.events(), "mousePressed") {
				if e.X < 0 || dist(Point{e.X, e.Y}, c.tg.Point) > aimRadius+1 {
					off++
				}
			}
		}
		if off > 0 {
			t.Errorf("%s: %d of %d clicks pressed at x < 0, outside the viewport, away from the checked point %v", c.name, off, n, c.tg.Point)
		}
	}
}

// Typos never change what a full field ends up with: no slip types an
// extra character, and none is made on the last character, so a field
// with maxlength equal to the text's length gets exactly the text.
func TestReviewTypoNeverAtLastCharInFullField(t *testing.T) {
	const text = "kittens"
	fixes := 0
	for seed := range uint64(400) {
		rg := newRig(t)
		h := NewHuman(HumanOptions{Mode: ModeCareful, Seed: seed, Platform: "linux", Clock: rg.clk})
		ctx := WithCallOptions(tctx(t), CallOptions{Typos: true})
		if err := h.TypeText(ctx, rg.s, text); err != nil {
			t.Fatal(err)
		}
		evs := rg.events()
		if got := typedMax(evs, len(text)); got != text {
			t.Fatalf("seed %d: a field with maxlength=%d ends up with %q", seed, len(text), got)
		}
		for _, e := range evs {
			if e.Code == "Backspace" && e.Type == "rawKeyDown" {
				fixes++
			}
		}
	}
	// The planner itself, with typos on every eligible letter: the slip
	// is a substitution, never on the last letter.
	p := profileFor(ModeCareful, 1)
	p.typoRate = 1
	plan := planType(NewRNG(1), p, text, false, true)
	if last := plan[len(plan)-1]; last.mistake || last.key.Code == "Backspace" {
		t.Fatal("a slip on the last character")
	}
	var out []rune
	for _, st := range plan {
		if st.key.Code == "Backspace" {
			out = out[:len(out)-1]
			continue
		}
		if len(out) >= len(text) {
			t.Fatal("more characters than the text before a correction")
		}
		out = append(out, []rune(st.key.Text)...)
	}
	if string(out) != text {
		t.Fatalf("typed %q", string(out))
	}
	if fixes == 0 {
		t.Fatal("no seed made a slip: the sweep tests nothing")
	}
}

// A notched wheel turns in whole notches only: a 250 px request arrives
// as 100 px notches, never as an odd split no wheel reports.
func TestReviewWheelNotchDeltas(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 3, "linux")
	if err := h.Wheel(tctx(t), rg.s, h.Position(rg.s), 0, 250); err != nil {
		t.Fatal(err)
	}
	var odd []float64
	for _, e := range ofType(rg.events(), "mouseWheel") {
		if math.Mod(math.Abs(e.DeltaY), notchPx) != 0 {
			odd = append(odd, e.DeltaY)
		}
	}
	if len(odd) > 0 {
		t.Fatalf("notched-wheel deltas that are not whole notches: %v", odd)
	}
}

// Long sensitive text keeps the fixed total cap even in the slowest
// configuration, with no typo or Backspace.
func TestReviewSensitiveCapLongSecret(t *testing.T) {
	secret := strings.Repeat("Aa1!xY9#", 8) // 64 characters, Shift on and off
	rg := newRig(t)
	h := NewHuman(HumanOptions{Mode: ModeCareful, Seed: 77, Platform: "linux", Clock: rg.clk, Speed: 2})
	ctx := WithCallOptions(tctx(t), CallOptions{Sensitive: true, Typos: true})
	start := rg.clk.Now().Sub(rg.start)
	if err := h.TypeText(ctx, rg.s, secret); err != nil {
		t.Fatal(err)
	}
	evs := rg.events()
	balanced(t, evs)
	if typed(evs) != secret {
		t.Fatal("sensitive text not typed exactly")
	}
	for _, e := range evs {
		if e.Code == "Backspace" {
			t.Fatal("Backspace in sensitive text")
		}
	}
	if d := evs[len(evs)-1].T - start; d > sensitiveMax {
		t.Fatalf("64 sensitive characters took %v", d)
	}
}

// A failing checkpoint while Shift is held between two capitals releases
// Shift and sends nothing more.
func TestReviewCheckpointReleasesShift(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeCareful, 5, "linux")
	calls := 0
	stop := errors.New("stop")
	ctx := WithCallOptions(tctx(t), CallOptions{Sensitive: true, Checkpoint: func(context.Context) error {
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	}})
	if err := h.TypeText(ctx, rg.s, "ABCD"); !errors.Is(err, stop) {
		t.Fatalf("err %v", err)
	}
	evs := rg.events()
	balanced(t, evs)
	if got := typed(evs); got != "A" {
		t.Fatalf("typed %q", got)
	}
	last := evs[len(evs)-1]
	if last.Type != "keyUp" || !strings.HasPrefix(last.Code, "Shift") || last.Modifiers != 0 && last.Modifiers != int64(ModShift) {
		t.Fatalf("last event %v", last)
	}
}

// Tiny, empty and huge targets and moves give finite whole-ish coordinates
// inside the box.
func TestReviewGeometryEdges(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeCareful, 9, "linux")
	ctx := tctx(t)
	targets := []Target{
		box(300, 300, 1, 1),
		box(10, 10, 0, 0),
		{Quad: Quad{}, Point: Point{5, 5}},
		box(0, 0, 3, 3),
		box(1e6, 1e6, 40, 40),
	}
	for _, tg := range targets {
		rg.reset()
		if err := h.Click(ctx, rg.s, tg, ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		for _, e := range rg.events() {
			if math.IsNaN(e.X) || math.IsNaN(e.Y) || math.IsInf(e.X, 0) || math.IsInf(e.Y, 0) || e.X < 0 || e.Y < 0 {
				t.Fatalf("%v: bad event %v", tg, e)
			}
		}
		x, y, w, hh := tg.Quad.Bounds()
		for _, e := range ofType(rg.events(), "mousePressed") {
			if tg.Quad.Area() >= 1 && (e.X < x || e.X > x+w || e.Y < y || e.Y > y+hh) {
				t.Fatalf("%v: pressed at %v,%v", tg, e.X, e.Y)
			}
		}
	}
	// Zero-distance move sends nothing and does not fail.
	rg.reset()
	at := h.Position(rg.s)
	if err := h.Move(ctx, rg.s, at, 0); err != nil {
		t.Fatal(err)
	}
	if n := len(rg.events()); n != 0 {
		t.Fatalf("%d events for a zero move", n)
	}
}

// Concurrent actions and Forget on one tab do not race (run with -race)
// and leave no button down.
func TestReviewConcurrentSameTab(t *testing.T) {
	rg := newRig(t)
	h := rg.human(ModeFast, 11, "linux")
	ctx := tctx(t)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.Click(ctx, rg.s, box(float64(100+100*i), 200, 60, 30), ClickOpts{})
			_ = h.TypeText(ctx, rg.s, "ab")
			_ = h.Wheel(ctx, rg.s, Point{300, 300}, 0, 120)
			h.Forget(rg.s)
		}()
	}
	wg.Wait()
	if b := h.base.state(rg.s).buttons; b != 0 {
		t.Fatalf("buttons %d", b)
	}
}

// On the host's real Chrome, editing keys and shortcuts sent without a
// native key code still edit (through the key's text or the editing
// commands), Enter makes a newline in a textarea, and a click right after
// Shift is not held back.
func TestReviewChromeEditingKeys(t *testing.T) {
	p, ctx := openEventsPage(t)
	for _, d := range []struct {
		name string
		drv  Driver
	}{
		{"plain", &Plain{Platform: HostPlatform}},
		{"human", NewHuman(HumanOptions{Mode: ModeFast, Seed: 3, Platform: HostPlatform})},
	} {
		t.Run(d.name, func(t *testing.T) {
			if err := p.w.CallValue(ctx, p.s, "", `function(){var f=document.getElementById('field');f.value='';f.focus();return true}`, nil, nil); err != nil {
				t.Fatal(err)
			}
			press := func(spec string) {
				t.Helper()
				c, err := ParseChord(spec, HostPlatform)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.drv.Key(ctx, p.s, c, KeyPress); err != nil {
					t.Fatal(err)
				}
			}
			typeText := func(s string) {
				t.Helper()
				if err := d.drv.TypeText(ctx, p.s, s); err != nil {
					t.Fatal(err)
				}
			}
			want := func(v string) {
				t.Helper()
				if got := p.value(t, ctx, "field"); got != v {
					t.Fatalf("field has %q, want %q", got, v)
				}
			}
			typeText("hello world")
			press("ControlOrMeta+A")
			typeText("xy")
			want("xy")
			press("ArrowLeft")
			press("Backspace")
			want("y")
			press("Delete")
			want("")
			typeText("abc")
			if HostPlatform.Mac() {
				press("Meta+ArrowLeft")
			} else {
				press("Home")
			}
			typeText("Z")
			want("Zabc")
			press("Shift+ArrowRight")
			press("Shift+ArrowRight")
			typeText("Q")
			want("ZQc")
			press("End")
			if HostPlatform.Mac() {
				press("Meta+ArrowRight")
			}
			press("Alt+Backspace")
			if HostPlatform.Mac() {
				want("")
			}

			// A click right after a Shift press arrives promptly.
			before := len(p.events(t, ctx))
			press("Shift")
			start := time.Now()
			if err := d.drv.Click(ctx, p.s, p.target(t, ctx, "btn"), ClickOpts{}); err != nil {
				t.Fatal(err)
			}
			evs := p.waitFor(t, ctx, func(evs []pageEvent) bool { return count(evs[min(before, len(evs)):], "click") > 0 })
			if count(evs[min(before, len(evs)):], "click") == 0 {
				t.Fatal("no click after Shift")
			}
			if el := time.Since(start); el > 3*time.Second {
				t.Fatalf("click after Shift took %v", el)
			}

			// Enter types a newline in a textarea.
			if err := p.w.CallValue(ctx, p.s, "", `function(){var a=document.getElementById('rv2ta');if(!a){a=document.createElement('textarea');a.id='rv2ta';document.body.appendChild(a)}a.value='';a.focus();return true}`, nil, nil); err != nil {
				t.Fatal(err)
			}
			typeText("a\nb")
			var v string
			if err := p.w.CallValue(ctx, p.s, "", `function(){return document.getElementById('rv2ta').value}`, nil, &v); err != nil {
				t.Fatal(err)
			}
			if v != "a\nb" {
				t.Fatalf("textarea has %q", v)
			}
		})
	}
}
