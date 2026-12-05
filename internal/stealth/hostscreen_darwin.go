package stealth

import (
	"context"
	"encoding/json"
	"math"
	"os/exec"
)

// hostScreenScript reads the main display (the one with the menu bar, the
// primary screen to Chrome) through AppKit. Frames are in points, which
// are Chrome's CSS pixels at zoom 1, with the origin at the bottom left.
const hostScreenScript = `ObjC.import("AppKit");
var s = $.NSScreen.screens.objectAtIndex(0), f = s.frame, v = s.visibleFrame;
JSON.stringify({x: f.origin.x, y: f.origin.y, w: f.size.width, h: f.size.height,
  vx: v.origin.x, vy: v.origin.y, vw: v.size.width, vh: v.size.height,
  dpr: s.backingScaleFactor, p3: !!s.canRepresentDisplayGamut($.NSDisplayGamutP3),
  edr: s.maximumPotentialExtendedDynamicRangeColorComponentValue})`

// hostFrame is what hostScreenScript prints.
type hostFrame struct {
	X, Y, W, H     float64
	VX, VY, VW, VH float64
	DPR            float64
	P3             bool
	EDR            float64
}

func readHostScreen(ctx context.Context) (Screen, bool) {
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", hostScreenScript).Output()
	if err != nil {
		return Screen{}, false
	}
	var f hostFrame
	if json.Unmarshal(out, &f) != nil {
		return Screen{}, false
	}
	return f.screen()
}

// screen converts AppKit's frames (bottom-left origin) to the screen a page
// sees (top-left origin, available area relative to the screen). The
// colour depth is what Chrome reports for such a display: 30 for a
// wide-gamut or high-dynamic-range one, 24 otherwise.
func (f hostFrame) screen() (Screen, bool) {
	r := func(v float64) int { return int(math.Round(v)) }
	if f.W < 1 || f.H < 1 || f.VW < 1 || f.VH < 1 || f.DPR <= 0 {
		return Screen{}, false
	}
	s := Screen{
		Width: r(f.W), Height: r(f.H),
		AvailWidth: r(f.VW), AvailHeight: r(f.VH),
		AvailLeft: r(f.VX - f.X), AvailTop: r((f.Y + f.H) - (f.VY + f.VH)),
		DPR: f.DPR, ColorDepth: 24,
	}
	if f.P3 || f.EDR > 1 {
		s.ColorDepth = 30
	}
	return s, true
}
