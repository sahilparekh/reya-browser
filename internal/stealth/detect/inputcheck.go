package detect

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// The input checks read the events the probe page recorded while the
// session's humanized driver clicked its elements and typed, and look at
// what behavioural scripts look at.

func isPointer(t string) bool {
	return strings.HasPrefix(t, "pointer") || strings.HasPrefix(t, "mouse") || t == "click" || t == "dblclick" || t == "contextmenu"
}

// click is one click and the events since the previous one.
type click struct {
	target string
	span   []event // from after the previous click to this click
}

func clicks(evs []event) []click {
	var out []click
	start := 0
	for i, e := range evs {
		if e.Type == "click" {
			out = append(out, click{target: e.Target, span: evs[start : i+1]})
			start = i + 1
		}
	}
	return out
}

func inputChecks(c *checker, obs *observation) {
	evs := obs.events
	if obs.inputErr != "" || len(evs) == 0 {
		msg := obs.inputErr
		if msg == "" {
			msg = "the page recorded no input events"
		}
		for _, id := range []string{"input.trusted", "input.pointer-sequence", "input.pointer-pressure", "input.mouse-trail",
			"input.movement", "input.screen-offset", "input.key-events", "input.key-timing"} {
			c.add("input", id, []string{msg}, "")
		}
		return
	}

	// isTrusted.
	var untrusted []string
	for _, e := range evs {
		if !e.Trusted {
			untrusted = append(untrusted, e.Type)
		}
	}
	var tp []string
	if len(untrusted) > 0 {
		tp = append(tp, fmt.Sprintf("%d untrusted events: %v", len(untrusted), first(untrusted, 8)))
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].TS < evs[i-1].TS {
			tp = append(tp, fmt.Sprintf("event time went backwards at %s", evs[i].Type))
			break
		}
	}
	c.add("input", "input.trusted", tp, fmt.Sprintf("%d events, %d untrusted", len(evs), len(untrusted)))

	cls := clicks(evs)
	want := []string{"pointerdown", "mousedown", "pointerup", "mouseup", "click"}
	var sp, trail []string
	var tev []string
	for _, cl := range cls {
		var seq []string
		downAt := -1
		for i, e := range cl.span {
			if slices.Contains(want, e.Type) {
				seq = append(seq, e.Type)
				if e.Type == "pointerdown" && downAt < 0 {
					downAt = i
				}
			}
		}
		if !slices.Equal(seq, want) {
			sp = append(sp, fmt.Sprintf("click on #%s came as %v", cl.target, seq))
			continue
		}
		before := cl.span[:downAt]
		var pm, mm int
		hovered := false
		for _, e := range before {
			switch e.Type {
			case "pointermove":
				pm++
			case "mousemove":
				mm++
			case "pointerover", "mouseover":
				hovered = hovered || e.Target == cl.target
			}
		}
		if pm == 0 || mm == 0 || pm != mm {
			sp = append(sp, fmt.Sprintf("click on #%s: %d pointermove and %d mousemove before it", cl.target, pm, mm))
		}
		if !hovered {
			sp = append(sp, fmt.Sprintf("click on #%s: the pointer never entered it before pressing", cl.target))
		}
		down, cev := cl.span[downAt], cl.span[len(cl.span)-1]
		if down.Button != 0 || down.Buttons != 1 || down.PType != "mouse" || cev.Detail != 1 || cev.Button != 0 {
			sp = append(sp, fmt.Sprintf("click on #%s: button %d buttons %d type %q detail %d", cl.target, down.Button, down.Buttons, down.PType, cev.Detail))
		}
		// The trail: how far the pointer travelled to this click, and in
		// how many moves.
		var moves []event
		for _, e := range before {
			if e.Type == "mousemove" {
				moves = append(moves, e)
			}
		}
		dist := 0.0
		if len(moves) > 0 {
			dist = math.Hypot(down.X-moves[0].X, down.Y-moves[0].Y)
		}
		need := 2
		if dist >= 200 {
			need = 10
		}
		tev = append(tev, fmt.Sprintf("#%s %d moves over %.0fpx", cl.target, len(moves), dist))
		if len(moves) < need {
			trail = append(trail, fmt.Sprintf("#%s: %d moves over %.0fpx (want at least %d)", cl.target, len(moves), dist, need))
		}
	}
	if len(cls) == 0 {
		sp = append(sp, "no click was recorded")
	}
	c.add("input", "input.pointer-sequence", sp, fmt.Sprintf("%d clicks: pointermove/mousemove, pointerover, then %v", len(cls), want))
	c.add("input", "input.mouse-trail", trail, strings.Join(tev, ", "))

	// Pressure: a mouse without pressure sensing reports 0.5 while a
	// button is down and 0 otherwise.
	var pp []string
	var pv []string
	wrong := 0
	for _, e := range evs {
		if !strings.HasPrefix(e.Type, "pointer") {
			continue
		}
		wantP := 0.0
		if e.Buttons != 0 {
			wantP = 0.5
		}
		if math.Abs(e.Pressure-wantP) > 0.01 {
			if wrong == 0 {
				pp = append(pp, fmt.Sprintf("%s with buttons %d has pressure %g (a mouse reports %g)", e.Type, e.Buttons, e.Pressure, wantP))
			}
			wrong++
		}
		if e.Type == "pointerdown" {
			pv = append(pv, fmt.Sprintf("%g", e.Pressure))
		}
	}
	if wrong > 1 {
		pp = append(pp, fmt.Sprintf("%d pointer events in all", wrong))
	}
	c.add("input", "input.pointer-pressure", pp, "pointerdown pressure "+strings.Join(pv, ","))

	// movementX/Y follow screenX/Y.
	var mp []string
	var moves []event
	for _, e := range evs {
		if e.Type == "mousemove" {
			moves = append(moves, e)
		}
	}
	bad, nonzero := 0, 0
	for i := 1; i < len(moves); i++ {
		a, b := moves[i-1], moves[i]
		if b.MX != 0 || b.MY != 0 {
			nonzero++
		}
		if math.Abs((b.SX-a.SX)-b.MX) > 1 || math.Abs((b.SY-a.SY)-b.MY) > 1 {
			bad++
		}
	}
	if nonzero == 0 {
		mp = append(mp, "movementX/Y are always 0")
	}
	if len(moves) > 1 && bad*20 > len(moves) {
		mp = append(mp, fmt.Sprintf("%d of %d moves have movementX/Y that do not match the change in screenX/Y", bad, len(moves)-1))
	}
	c.add("input", "input.movement", mp, fmt.Sprintf("%d moves, %d with movement, %d mismatched", len(moves), nonzero, bad))

	// screenX-clientX is the window's content origin: constant, and inside
	// the window.
	var op []string
	offs := map[[2]float64]int{}
	for _, e := range evs {
		if isPointer(e.Type) {
			offs[[2]float64{e.SX - e.X, e.SY - e.Y}]++
		}
	}
	var keys [][2]float64
	for k := range offs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]float64) int { return offs[b] - offs[a] })
	if len(keys) > 0 {
		k0 := keys[0]
		for _, k := range keys[1:] {
			if math.Abs(k[0]-k0[0]) > 1 || math.Abs(k[1]-k0[1]) > 1 {
				op = append(op, fmt.Sprintf("screen-client offset changes between events: %v and %v", k0, k))
				break
			}
		}
		// The window as it was while the input happened.
		if l := obs.live.Win; len(l) == 6 {
			fx, fy := float64(l[0]-l[4]), float64(l[1]-l[5])
			sx, sy := float64(l[2]), float64(l[3])
			if k0[0] < sx-1 || k0[0] > sx+fx+1 || k0[1] < sy-1 || k0[1] > sy+fy+1 {
				op = append(op, fmt.Sprintf("screen-client offset %v is outside the window at %v,%v (frame %vx%v)", k0, sx, sy, fx, fy))
			}
		}
	}
	c.add("input", "input.screen-offset", op, fmt.Sprintf("offsets %v", keys))

	keyChecks(c, evs)
}

// expectedKey is what a US keyboard gives for a printable character.
func expectedKey(r rune) (code string, keyCode int, shift bool, ok bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return "Key" + strings.ToUpper(string(r)), int(r - 'a' + 'A'), false, true
	case r >= 'A' && r <= 'Z':
		return "Key" + string(r), int(r), true, true
	case r >= '0' && r <= '9':
		return "Digit" + string(r), int(r), false, true
	case r == ' ':
		return "Space", 32, false, true
	}
	return "", 0, false, false
}

func keyChecks(c *checker, evs []event) {
	var kp []string
	var downs []event
	shiftDown := false
	for i, e := range evs {
		switch e.Type {
		case "keydown":
			if e.Key == "Shift" {
				shiftDown = true
				if e.KeyCode != 16 || !strings.HasPrefix(e.Code, "Shift") {
					kp = append(kp, fmt.Sprintf("Shift came as code %q keyCode %d", e.Code, e.KeyCode))
				}
				continue
			}
			if e.Key == "Backspace" {
				continue
			}
			rs := []rune(e.Key)
			if len(rs) != 1 {
				continue
			}
			downs = append(downs, e)
			code, kc, shift, ok := expectedKey(rs[0])
			if !ok {
				continue
			}
			if e.Code != code || e.KeyCode != kc {
				kp = append(kp, fmt.Sprintf("%q came as code %q keyCode %d (want %q %d)", e.Key, e.Code, e.KeyCode, code, kc))
			}
			if shift && !shiftDown {
				kp = append(kp, fmt.Sprintf("%q was typed without Shift held", e.Key))
			}
			// keypress and input follow, then keyup of the same code.
			var press, inp, up bool
			for _, f := range evs[i+1:] {
				switch {
				case f.Type == "keypress" && f.Key == e.Key:
					press = true
				case f.Type == "input":
					inp = true
				case f.Type == "keyup" && f.Code == e.Code:
					up = true
				}
				if up {
					break
				}
			}
			if !press || !inp || !up {
				kp = append(kp, fmt.Sprintf("%q: keypress %v input %v keyup %v", e.Key, press, inp, up))
			}
		case "keyup":
			if e.Key == "Shift" {
				shiftDown = false
			}
		}
	}
	if len(downs) == 0 {
		kp = append(kp, "no key was typed")
	}
	c.add("input", "input.key-events", kp, fmt.Sprintf("%d printable keys with key, code and keyCode", len(downs)))

	// Rhythm: hold times and gaps between keys vary like a person's.
	var holds, gaps []float64
	for i, d := range downs {
		for _, f := range evs {
			if f.Type == "keyup" && f.Code == d.Code && f.TS >= d.TS {
				holds = append(holds, f.TS-d.TS)
				break
			}
		}
		if i > 0 {
			gaps = append(gaps, d.TS-downs[i-1].TS)
		}
	}
	var tp []string
	for _, x := range []struct {
		name string
		v    []float64
	}{{"hold times", holds}, {"gaps between keys", gaps}} {
		if len(x.v) < 3 {
			tp = append(tp, "too few keys to judge "+x.name)
			continue
		}
		if distinct(x.v) < 3 || stddev(x.v) < 3 {
			tp = append(tp, fmt.Sprintf("%s barely vary: %v", x.name, first(fmtMs(x.v), 6)))
		}
		if slices.Min(x.v) <= 0 {
			tp = append(tp, fmt.Sprintf("a key %s of 0 ms", x.name))
		}
	}
	c.add("input", "input.key-timing", tp, fmt.Sprintf("hold %s ms (sd %.0f), gap %s ms (sd %.0f)",
		minMax(holds), stddev(holds), minMax(gaps), stddev(gaps)))
}

func first[T any](l []T, n int) []T {
	if len(l) > n {
		return l[:n]
	}
	return l
}

func distinct(v []float64) int {
	seen := map[float64]bool{}
	for _, x := range v {
		seen[math.Round(x)] = true
	}
	return len(seen)
}

func stddev(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += x
	}
	mean := sum / float64(len(v))
	var ss float64
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}
	return math.Sqrt(ss / float64(len(v)))
}

func minMax(v []float64) string {
	if len(v) == 0 {
		return "none"
	}
	return fmt.Sprintf("%.0f-%.0f", slices.Min(v), slices.Max(v))
}

func fmtMs(v []float64) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i] = fmt.Sprintf("%.0f", x)
	}
	return out
}
