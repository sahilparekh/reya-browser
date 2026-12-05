package input

import (
	"context"
	"math"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// eventsPage records every input event it sees, with what a detection
// script would look at, into a hidden element the test reads back.
const eventsPage = `<!doctype html><html><head><meta charset="utf-8"><style>
body{margin:0;height:4000px;font:14px sans-serif}
#btn{position:absolute;left:380px;top:260px;width:140px;height:40px}
#field{position:absolute;left:60px;top:420px;width:300px}
#secret{position:absolute;left:60px;top:470px;width:300px}
#log{display:none}
</style></head><body>
<button id="btn">Press</button>
<input id="field" autocomplete="off">
<input id="secret" type="password" autocomplete="off">
<pre id="log">[]</pre>
<pre id="plog" style="display:none">[]</pre>
<script>
var log = [];
function rec(e) {
  log.push({type: e.type, trusted: e.isTrusted, x: e.clientX, y: e.clientY, sx: e.screenX, sy: e.screenY,
    mx: e.movementX, my: e.movementY, buttons: e.buttons, button: e.button, detail: e.detail,
    key: e.key, code: e.code, dy: e.deltaY, target: (e.target && e.target.id) || ''});
  document.getElementById('log').textContent = JSON.stringify(log);
}
['mousemove','mousedown','mouseup','click','dblclick','keydown','keyup','wheel'].forEach(function(t){
  addEventListener(t, rec, true);
});
var plog = [];
function prec(e) {
  plog.push({type: e.type, trusted: e.isTrusted, pointerType: e.pointerType, pressure: e.pressure,
    buttons: e.buttons, button: e.button, width: e.width, height: e.height, tiltX: e.tiltX, tiltY: e.tiltY,
    twist: e.twist, tangentialPressure: e.tangentialPressure, altitudeAngle: e.altitudeAngle,
    azimuthAngle: e.azimuthAngle, isPrimary: e.isPrimary, pointerId: e.pointerId});
  document.getElementById('plog').textContent = JSON.stringify(plog);
}
['pointerdown','pointermove','pointerup','pointerover','pointerenter'].forEach(function(t){
  addEventListener(t, prec, true);
});
</script></body></html>`

type pageEvent struct {
	Type    string  `json:"type"`
	Trusted bool    `json:"trusted"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	SX      float64 `json:"sx"`
	SY      float64 `json:"sy"`
	MX      float64 `json:"mx"`
	MY      float64 `json:"my"`
	Buttons int     `json:"buttons"`
	Button  int     `json:"button"`
	Detail  int     `json:"detail"`
	Key     string  `json:"key"`
	Code    string  `json:"code"`
	DY      float64 `json:"dy"`
	Target  string  `json:"target"`
}

// pointerEvent is what a page reads from a pointer event to tell a real
// mouse from a synthetic one.
type pointerEvent struct {
	Type               string   `json:"type"`
	Trusted            bool     `json:"trusted"`
	PointerType        string   `json:"pointerType"`
	Pressure           float64  `json:"pressure"`
	Buttons            int      `json:"buttons"`
	Button             int      `json:"button"`
	Width              float64  `json:"width"`
	Height             float64  `json:"height"`
	TiltX              float64  `json:"tiltX"`
	TiltY              float64  `json:"tiltY"`
	Twist              float64  `json:"twist"`
	TangentialPressure float64  `json:"tangentialPressure"`
	AltitudeAngle      *float64 `json:"altitudeAngle"`
	AzimuthAngle       *float64 `json:"azimuthAngle"`
	IsPrimary          bool     `json:"isPrimary"`
	PointerID          int      `json:"pointerId"`
}

func (p *chromePage) pointerEvents(t *testing.T, ctx context.Context) []pointerEvent {
	t.Helper()
	var out []pointerEvent
	if err := p.w.CallValue(ctx, p.s, "", `function(){return JSON.parse(document.getElementById('plog').textContent)}`, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type chromePage struct {
	s *cdp.Session
	w *worlds.Registry
}

// slow scales the test's own waits on CI machines.
func slow(d time.Duration) time.Duration {
	if os.Getenv("CI") != "" {
		return 3 * d
	}
	return d
}

func openEventsPage(t *testing.T) (*chromePage, context.Context) {
	t.Helper()
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	site.HandleFunc("app.test", "/input-events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(eventsPage))
	})
	b := chrometest.Launch(t, chrometest.Options(t, site))
	ctx, cancel := context.WithTimeout(context.Background(), slow(90*time.Second))
	t.Cleanup(cancel)
	m := targets.New(b.Conn(), targets.Options{})
	t.Cleanup(m.Close)
	w, err := worlds.New(b.Conn(), "", worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctx, "https://app.test/input-events", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p := &chromePage{s: tg.Session(), w: w}
	w.Track(p.s)
	_ = p.s.Call(ctx, "Page.bringToFront", nil, nil)
	for {
		var ready bool
		err := w.CallValue(ctx, p.s, "", `function(){return document.readyState==='complete'&&!!document.getElementById('log')}`, nil, &ready)
		if err == nil && ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the page did not load: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return p, ctx
}

func (p *chromePage) events(t *testing.T, ctx context.Context) []pageEvent {
	t.Helper()
	var out []pageEvent
	if err := p.w.CallValue(ctx, p.s, "", `function(){return JSON.parse(document.getElementById('log').textContent)}`, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (p *chromePage) target(t *testing.T, ctx context.Context, id string) Target {
	t.Helper()
	var r struct{ X, Y, W, H float64 }
	if err := p.w.CallValue(ctx, p.s, "", `function(id){var r=document.getElementById(id).getBoundingClientRect();return {X:r.left,Y:r.top,W:r.width,H:r.height}}`, []any{id}, &r); err != nil {
		t.Fatal(err)
	}
	return box(r.X, r.Y, r.W, r.H)
}

func (p *chromePage) value(t *testing.T, ctx context.Context, id string) string {
	t.Helper()
	var v string
	if err := p.w.CallValue(ctx, p.s, "", `function(id){return document.getElementById(id).value}`, []any{id}, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// waitFor polls the page's log until ok accepts it.
func (p *chromePage) waitFor(t *testing.T, ctx context.Context, ok func([]pageEvent) bool) []pageEvent {
	t.Helper()
	deadline := time.Now().Add(slow(15 * time.Second))
	for {
		evs := p.events(t, ctx)
		if ok(evs) || time.Now().After(deadline) {
			return evs
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func count(evs []pageEvent, typ string) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// A real page sees trusted events that hold together the way a real
// mouse's and keyboard's do.
func TestChromeHumanInput(t *testing.T) {
	p, ctx := openEventsPage(t)
	h := NewHuman(HumanOptions{Mode: ModeFast, Seed: 21, Platform: HostPlatform})

	t.Run("click", func(t *testing.T) {
		tg := p.target(t, ctx, "btn")
		if err := h.Click(ctx, p.s, tg, ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		evs := p.waitFor(t, ctx, func(evs []pageEvent) bool { return count(evs, "click") > 0 })
		if count(evs, "click") != 1 {
			t.Fatalf("no click: %+v", evs)
		}
		moves := 0
		var prev *pageEvent
		offX, offY := math.NaN(), math.NaN()
		for i := range evs {
			e := &evs[i]
			if !e.Trusted {
				t.Fatalf("untrusted %+v", e)
			}
			if e.Type == "keydown" || e.Type == "keyup" {
				continue
			}
			// The screen position is the client position plus a fixed offset.
			if math.IsNaN(offX) {
				offX, offY = e.SX-e.X, e.SY-e.Y
			} else if e.SX-e.X != offX || e.SY-e.Y != offY {
				t.Fatalf("screen and client positions drift: %+v", e)
			}
			switch e.Type {
			case "mousemove":
				if prev != nil && (math.Abs(e.MX-(e.X-prev.X)) > 1 || math.Abs(e.MY-(e.Y-prev.Y)) > 1) {
					t.Fatalf("movement %v,%v does not match the move from %v,%v to %v,%v", e.MX, e.MY, prev.X, prev.Y, e.X, e.Y)
				}
				if e.Buttons != 0 {
					t.Fatalf("buttons held while hovering: %+v", e)
				}
				moves++
				prev = e
			case "mousedown":
				if moves < 3 {
					t.Fatalf("only %d moves before the press", moves)
				}
				x, y, w, hh := tg.Quad.Bounds()
				if e.X < x || e.X > x+w || e.Y < y || e.Y > y+hh || e.Target != "btn" || e.Buttons != 1 || e.Detail != 1 {
					t.Fatalf("press %+v outside %v", e, tg.Quad)
				}
				if prev != nil && (e.X != prev.X || e.Y != prev.Y) {
					t.Fatalf("pressed at %v,%v away from the pointer at %v,%v", e.X, e.Y, prev.X, prev.Y)
				}
			case "mouseup", "click":
				if e.Target != "btn" || e.Buttons != 0 {
					t.Fatalf("%+v", e)
				}
			}
		}
	})

	t.Run("double click", func(t *testing.T) {
		tg := p.target(t, ctx, "btn")
		if err := h.Click(ctx, p.s, tg, ClickOpts{Count: 2}); err != nil {
			t.Fatal(err)
		}
		evs := p.waitFor(t, ctx, func(evs []pageEvent) bool { return count(evs, "dblclick") > 0 })
		if count(evs, "dblclick") != 1 {
			t.Fatalf("no dblclick: %+v", evs)
		}
	})

	// Pointer events carry what a real mouse reports: pressure 0.5 while a
	// button is down and 0 otherwise, a 1x1 contact, no tilt or twist.
	t.Run("pointer properties", func(t *testing.T) {
		for _, d := range []struct {
			name string
			drv  Driver
		}{{"plain", &Plain{Platform: HostPlatform}}, {"human", h}} {
			before := len(p.pointerEvents(t, ctx))
			if _, err := d.drv.Drag(ctx, p.s, p.target(t, ctx, "btn"), box(600, 100, 20, 20), 5); err != nil {
				t.Fatal(err)
			}
			if err := d.drv.Move(ctx, p.s, Point{700, 200}, 0); err != nil {
				t.Fatal(err)
			}
			var evs []pointerEvent
			deadline := time.Now().Add(slow(15 * time.Second))
			for {
				evs = p.pointerEvents(t, ctx)[before:]
				ups, lateMoves := 0, 0
				for _, e := range evs {
					if e.Type == "pointerup" {
						ups++
					} else if ups > 0 && e.Type == "pointermove" {
						lateMoves++
					}
				}
				if ups > 0 && lateMoves > 0 || time.Now().After(deadline) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			seen := map[string]bool{}
			for _, e := range evs {
				key := e.Type
				if e.Type == "pointermove" && e.Buttons != 0 {
					key = "pointermove-down"
				}
				seen[key] = true
				want := 0.0
				if e.Buttons != 0 {
					want = 0.5
				}
				if !e.Trusted || e.PointerType != "mouse" || e.Pressure != want || e.Width != 1 || e.Height != 1 ||
					e.TiltX != 0 || e.TiltY != 0 || e.Twist != 0 || e.TangentialPressure != 0 || !e.IsPrimary ||
					e.PointerID != 1 || e.AltitudeAngle != nil && math.Abs(*e.AltitudeAngle-math.Pi/2) > 1e-9 ||
					e.AzimuthAngle != nil && *e.AzimuthAngle != 0 {
					t.Errorf("%s: %s not like a real mouse: %+v", d.name, key, e)
				}
				if e.Type == "pointerdown" && e.Buttons != 1 || e.Type == "pointerup" && e.Buttons != 0 {
					t.Errorf("%s: %s buttons %d", d.name, e.Type, e.Buttons)
				}
			}
			for _, k := range []string{"pointerdown", "pointermove-down", "pointerup", "pointermove"} {
				if !seen[k] {
					t.Errorf("%s: no %s seen: %+v", d.name, k, evs)
				}
			}
		}
	})

	t.Run("type", func(t *testing.T) {
		if err := h.Click(ctx, p.s, p.target(t, ctx, "field"), ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		const text = "Hello, World! It's 2026 ü"
		cctx := WithCallOptions(ctx, CallOptions{Mode: ModeCareful, Typos: true})
		if err := h.TypeText(cctx, p.s, text); err != nil {
			t.Fatal(err)
		}
		if got := p.value(t, ctx, "field"); got != text {
			t.Fatalf("field has %q", got)
		}
		evs := p.events(t, ctx)
		keys := 0
		for _, e := range evs {
			if e.Type == "keydown" {
				keys++
				if !e.Trusted {
					t.Fatalf("untrusted key %+v", e)
				}
			}
		}
		if keys < len(text)-2 {
			t.Fatalf("only %d keydowns", keys)
		}
	})

	t.Run("sensitive", func(t *testing.T) {
		if err := h.Click(ctx, p.s, p.target(t, ctx, "secret"), ClickOpts{}); err != nil {
			t.Fatal(err)
		}
		const secret = "Pa55-word!"
		sctx := WithCallOptions(ctx, CallOptions{Mode: ModeCareful, Sensitive: true, Typos: true})
		for _, piece := range []string{"Pa55", "-word!"} {
			if err := h.TypeText(sctx, p.s, piece); err != nil {
				t.Fatal(err)
			}
		}
		if p.value(t, ctx, "secret") != secret {
			t.Fatal("the secret field does not hold the secret")
		}
		for _, e := range p.events(t, ctx) {
			if e.Key == "Backspace" && e.Target == "secret" {
				t.Fatal("a correction in sensitive typing")
			}
		}
	})

	t.Run("wheel", func(t *testing.T) {
		before := len(p.events(t, ctx))
		if err := h.Wheel(ctx, p.s, Point{300, 200}, 0, 900); err != nil {
			t.Fatal(err)
		}
		wheelSum := func(evs []pageEvent) (sum float64) {
			for _, e := range evs {
				if e.Type == "wheel" {
					sum += e.DY
				}
			}
			return sum
		}
		// The page may still be handling the last events when the call
		// returns: wait until the deltas have all arrived.
		evs := p.waitFor(t, ctx, func(evs []pageEvent) bool { return wheelSum(evs[min(before, len(evs)):]) >= 899 })
		evs = evs[min(before, len(evs)):]
		if count(evs, "wheel") < 3 {
			t.Fatalf("wheel came as %d events", count(evs, "wheel"))
		}
		var sum float64
		for _, e := range evs {
			if e.Type == "wheel" {
				if !e.Trusted || e.DY <= 0 {
					t.Fatalf("%+v", e)
				}
				sum += e.DY
			}
		}
		// The page sees each delta rounded to its device pixels.
		if math.Abs(sum-900) > float64(count(evs, "wheel")) {
			t.Fatalf("wheel deltas add up to %v", sum)
		}
		var y float64
		deadline := time.Now().Add(slow(15 * time.Second))
		for time.Now().Before(deadline) {
			if err := p.w.CallValue(ctx, p.s, "", `function(){return scrollY}`, nil, &y); err != nil {
				t.Fatal(err)
			}
			if y > 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if y <= 0 {
			t.Fatal("the page did not scroll")
		}
	})
}
