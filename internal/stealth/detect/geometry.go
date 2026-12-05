package detect

import (
	"fmt"
	"math"
	"regexp"
	"slices"
)

// geometry is what probeGeometry (collect.js) read in one page, frame or
// popup: the screen, the window on it, and the CSS media features that
// describe the display.
type geometry struct {
	// Screen is [width, height, availWidth, availHeight, availLeft,
	// availTop, colorDepth, pixelDepth].
	Screen []int `json:"screen"`
	// Win is [outerWidth, outerHeight, innerWidth, innerHeight, screenX,
	// screenY].
	Win []int   `json:"win"`
	DPR float64 `json:"dpr"`
	// VV is the visual viewport: [width, height, scale].
	VV []float64 `json:"vv"`
	// Waited is how long the context waited for its window to have a size
	// (milliseconds).
	Waited int `json:"waited"`
	Media  struct {
		DeviceWidth  bool  `json:"deviceWidth"`
		DeviceHeight bool  `json:"deviceHeight"`
		Aspect       bool  `json:"aspect"`
		Resolution   bool  `json:"resolution"`
		Color        []int `json:"color"`
		P3           bool  `json:"p3"`
		Rec2020      bool  `json:"rec2020"`
		HDR          bool  `json:"hdr"`
		Landscape    bool  `json:"landscape"`
	} `json:"media"`
}

// complete reports whether every array has its length.
func (g *geometry) complete() bool {
	return g != nil && len(g.Screen) == 8 && len(g.Win) == 6
}

func (g *geometry) String() string {
	if !g.complete() {
		return "incomplete"
	}
	s, w := g.Screen, g.Win
	return fmt.Sprintf("screen %dx%d avail %dx%d at %d,%d depth %d/%d dpr %g; window outer %dx%d inner %dx%d at %d,%d; css color %v p3 %v hdr %v",
		s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], g.DPR, w[0], w[1], w[2], w[3], w[4], w[5], g.Media.Color, g.Media.P3, g.Media.HDR)
}

// geometryProblems checks one context's screen and window against the
// invariants every real Chrome keeps, whatever the display: they are what a
// detection script can cross-check without knowing the machine. The colour
// invariants are colorProblems'.
//
//	available area   inside the screen
//	pixelDepth       equals colorDepth
//	device-*         (device-width), (device-height), (device-aspect-ratio) are the screen's
//	(resolution)     is devicePixelRatio
//	orientation      landscape exactly when the screen is at least as wide as tall
//	window           has an outer size; inner ≤ outer; the outer window lies inside the
//	                 available area (Chrome moves and shrinks a new window to fit there)
//	visual viewport  no larger than the layout viewport, at scale 1
func geometryProblems(g *geometry) []string {
	if !g.complete() {
		return []string{"the screen and window could not be read"}
	}
	var p []string
	s, w := g.Screen, g.Win
	width, height, aw, ah, al, at, depth, pixel := s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7]
	if width <= 0 || height <= 0 {
		p = append(p, fmt.Sprintf("a %dx%d screen", width, height))
	}
	if al < 0 || at < 0 || aw <= 0 || ah <= 0 || al+aw > width || at+ah > height {
		p = append(p, fmt.Sprintf("the available area %dx%d at %d,%d is not inside the %dx%d screen", aw, ah, al, at, width, height))
	}
	if pixel != depth {
		p = append(p, fmt.Sprintf("screen.pixelDepth %d differs from screen.colorDepth %d", pixel, depth))
	}
	if !g.Media.DeviceWidth || !g.Media.DeviceHeight || !g.Media.Aspect {
		p = append(p, fmt.Sprintf("CSS device-width/height/aspect-ratio disagree with the %dx%d screen", width, height))
	}
	if !g.Media.Resolution {
		p = append(p, fmt.Sprintf("CSS (resolution) is not devicePixelRatio %g", g.DPR))
	}
	if g.Media.Landscape != (width >= height) {
		p = append(p, fmt.Sprintf("CSS orientation landscape=%v on a %dx%d screen", g.Media.Landscape, width, height))
	}
	ow, oh, iw, ih, x, y := w[0], w[1], w[2], w[3], w[4], w[5]
	switch {
	case ow <= 0 || oh <= 0:
		p = append(p, "the window has no outer size")
	default:
		if iw > ow || ih > oh {
			p = append(p, fmt.Sprintf("the viewport %dx%d is larger than the window %dx%d", iw, ih, ow, oh))
		}
		if x < al || y < at || x+ow > al+aw || y+oh > at+ah {
			p = append(p, fmt.Sprintf("the %dx%d window at %d,%d reaches outside the available area %dx%d at %d,%d",
				ow, oh, x, y, aw, ah, al, at))
		}
	}
	if v := g.VV; len(v) == 3 && (v[0] > float64(iw)+0.5 || v[1] > float64(ih)+0.5 || math.Abs(v[2]-1) > 1e-6) {
		p = append(p, fmt.Sprintf("the visual viewport %gx%g at scale %g does not fit the %dx%d viewport", v[0], v[1], v[2], iw, ih))
	}
	return p
}

// colorProblems checks screen.colorDepth against the CSS colour media
// features: exactly one (color: N) matches and colorDepth = 3N (24 ↔ 8,
// 30 ↔ 10); on macOS a 30-bit screen is also wide-gamut ((color-gamut:
// p3)), since Chrome reports 30 bits only for an extended-dynamic-range
// display and every such Mac display is P3. Headless Chrome reports 8 bits
// and sRGB to CSS whatever its screen, so a real wide-gamut display shown
// in headless breaks these (a known tell of the mode).
func colorProblems(g *geometry, mac bool) []string {
	if !g.complete() {
		return nil
	}
	var p []string
	depth := g.Screen[6]
	switch c := g.Media.Color; {
	case len(c) != 1:
		p = append(p, fmt.Sprintf("CSS (color: N) matches %v, not one value", c))
	case depth != 3*c[0]:
		p = append(p, fmt.Sprintf("screen.colorDepth %d but CSS says %d bits per colour ((color: %d)); a real Chrome reports colorDepth %d with it",
			depth, c[0], c[0], 3*c[0]))
	}
	if mac && depth == 30 && !g.Media.P3 {
		p = append(p, "a 30-bit screen on macOS without (color-gamut: p3): a Mac display Chrome reports 30 bits for is wide-gamut")
	}
	return p
}

// namedGeometry is a context's geometry with its name.
type namedGeometry struct {
	name string
	g    *geometry
	// sameWindow: a frame, which shares its page's window; a popup has a
	// window of its own on the same screen.
	sameWindow bool
}

// unsized reports a window that has no size at all yet: a frame in a
// renderer of its own can read 0 for every window metric until its view size
// arrives (a real Chrome does the same), so it is not compared.
func unsized(g *geometry) bool {
	return g.complete() && g.Win[0] == 0 && g.Win[1] == 0 && g.Win[2] == 0 && g.Win[3] == 0
}

// geometryAgreement checks that frames and popups see the page's screen
// (and frames its window): a browser has one screen, whatever reads it.
// Contexts whose window still had no size are returned in pending, not as
// problems.
func geometryAgreement(top *geometry, others []namedGeometry) (p, pending []string) {
	for _, o := range others {
		switch {
		case !o.g.complete():
			p = append(p, o.name+" reported no screen")
		case unsized(o.g) && slices.Equal(o.g.Screen, top.Screen):
			pending = append(pending, fmt.Sprintf("%s had no window size after %d ms", o.name, o.g.Waited))
		case !slices.Equal(o.g.Screen, top.Screen) || o.g.DPR != top.DPR:
			p = append(p, fmt.Sprintf("%s sees screen %v at dpr %g, the page %v at dpr %g", o.name, o.g.Screen, o.g.DPR, top.Screen, top.DPR))
		case o.sameWindow && (o.g.Win[0] != top.Win[0] || o.g.Win[1] != top.Win[1] || o.g.Win[4] != top.Win[4] || o.g.Win[5] != top.Win[5]):
			p = append(p, fmt.Sprintf("%s sees window %v, the page %v", o.name, o.g.Win, top.Win))
		case !slices.Equal(o.g.Media.Color, top.Media.Color) || o.g.Media.P3 != top.Media.P3 || o.g.Media.HDR != top.Media.HDR:
			p = append(p, o.name+" sees other colour media features than the page")
		}
	}
	return p, pending
}

// macPanel is the default size of a built-in Mac display.
type macPanel struct {
	w, h  int
	model string
	// proChip: only models with a Pro, Max or Ultra chip (or Intel) have it.
	proChip bool
}

// macPanels are built-in notch displays at their default size (CSS pixels,
// ratio 2). All are wide-gamut (P3) panels.
var macPanels = []macPanel{
	{1470, 956, "13-inch MacBook Air", false},
	{1710, 1107, "15-inch MacBook Air", false},
	{1512, 982, "14-inch MacBook Pro", false},
	{1728, 1117, "16-inch MacBook Pro", true},
}

// baseAppleChip is a WebGL renderer naming an Apple chip without Pro, Max
// or Ultra ("ANGLE (Apple, ANGLE Metal Renderer: Apple M4, Unspecified
// Version)").
var baseAppleChip = regexp.MustCompile(`Apple M\d+(?:[,)]| [^PMU])`)

// hardwareProblems checks a macOS screen against the machine the page can
// see: the default size of a built-in notch display names a MacBook model,
// whose panel is wide-gamut (colorDepth 30) and whose chip is known; a page
// compares that with screen.colorDepth and WebGL's renderer.
func hardwareProblems(g *geometry, renderer string) []string {
	if !g.complete() || g.DPR != 2 {
		return nil
	}
	var p []string
	for _, m := range macPanels {
		if g.Screen[0] != m.w || g.Screen[1] != m.h {
			continue
		}
		if g.Screen[6] != 30 {
			p = append(p, fmt.Sprintf("a %dx%d screen is the built-in display of a %s, a wide-gamut panel Chrome reports 30 bits for, but colorDepth is %d",
				m.w, m.h, m.model, g.Screen[6]))
		}
		if m.proChip && baseAppleChip.MatchString(renderer) {
			p = append(p, fmt.Sprintf("a %dx%d screen is the built-in display of a %s, which comes with a Pro or Max chip, not an %s (WebGL renderer %q)",
				m.w, m.h, m.model, chipName(renderer), renderer))
		}
	}
	return p
}

// chipName is the "Apple Mn" part of a renderer string.
func chipName(renderer string) string {
	if m := regexp.MustCompile(`Apple M\d+`).FindString(renderer); m != "" {
		return m
	}
	return renderer
}
