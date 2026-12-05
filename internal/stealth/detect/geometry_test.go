package detect

import (
	"strings"
	"testing"
)

// geo builds a geometry: screen [w h aw ah al at depth pixel], window
// [ow oh iw ih x y], ratio, and the colour media features.
func geo(screen, win []int, dpr float64, color int, p3 bool) *geometry {
	g := &geometry{Screen: screen, Win: win, DPR: dpr, VV: []float64{float64(win[2]), float64(win[3]), 1}}
	g.Media.DeviceWidth, g.Media.DeviceHeight, g.Media.Aspect, g.Media.Resolution = true, true, true, true
	g.Media.Color, g.Media.P3, g.Media.Landscape = []int{color}, p3, screen[0] >= screen[1]
	return g
}

// The invariants hold for what real browsers report, and each one is
// noticed when broken. The broken cases include what a headless browser
// showed with the earlier Mac personas: a 30-bit screen whose CSS says 8
// bits and sRGB, and a near-maximized window that reaches past the screen
// from Chrome's default place.
func TestGeometryProblems(t *testing.T) {
	// Regular Chrome on a 15-inch MacBook Air (built-in display, Dock shown).
	macAir := func() *geometry {
		return geo([]int{1710, 1107, 1710, 993, 0, 34, 30, 30}, []int{1200, 949, 1200, 862, 22, 56}, 2, 10, true)
	}
	// Headless with an external-monitor persona.
	external := func() *geometry {
		return geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{1600, 900, 1600, 813, 22, 47}, 2, 8, false)
	}
	// Linux headless, no frame.
	linux := func() *geometry {
		return geo([]int{1366, 768, 1366, 768, 0, 0, 24, 24}, []int{1280, 700, 1280, 700, 0, 0}, 1, 8, false)
	}
	for name, g := range map[string]*geometry{"mac air": macAir(), "external": external(), "linux": linux()} {
		if p := append(geometryProblems(g), colorProblems(g, true)...); len(p) > 0 {
			t.Errorf("%s: %v", name, p)
		}
		if p := hardwareProblems(g, "ANGLE (Apple, ANGLE Metal Renderer: Apple M4, Unspecified Version)"); len(p) > 0 {
			t.Errorf("%s hardware: %v", name, p)
		}
	}

	broken := map[string]struct {
		g    *geometry
		mac  bool
		want string
	}{
		"old headless persona colour": {geo([]int{1728, 1117, 1728, 1079, 0, 38, 30, 30}, []int{1703, 1037, 1703, 950, 22, 60}, 2, 8, false),
			true, "screen.colorDepth 30 but CSS says 8 bits"},
		"30-bit without p3": {func() *geometry { g := macAir(); g.Media.P3 = false; return g }(), true, "without (color-gamut: p3)"},
		"window past the screen": {geo([]int{1440, 900, 1440, 875, 0, 25, 24, 24}, []int{1430, 870, 1430, 783, 22, 47}, 2, 8, false),
			false, "reaches outside the available area"},
		"window above the menu bar": {func() *geometry { g := macAir(); g.Win[5] = 0; return g }(), true, "reaches outside the available area"},
		"viewport larger":           {func() *geometry { g := linux(); g.Win[2] = 1300; return g }(), false, "viewport 1300x700 is larger"},
		"no outer size":             {func() *geometry { g := linux(); g.Win[0] = 0; return g }(), false, "no outer size"},
		"pixel depth":               {func() *geometry { g := linux(); g.Screen[7] = 32; return g }(), false, "pixelDepth 32"},
		"avail outside":             {func() *geometry { g := linux(); g.Screen[3] = 800; return g }(), false, "not inside"},
		"device width":              {func() *geometry { g := linux(); g.Media.DeviceWidth = false; return g }(), false, "device-width"},
		"resolution":                {func() *geometry { g := linux(); g.Media.Resolution = false; return g }(), false, "(resolution)"},
		"orientation":               {func() *geometry { g := linux(); g.Media.Landscape = false; return g }(), false, "orientation"},
		"two colours":               {func() *geometry { g := linux(); g.Media.Color = []int{8, 10}; return g }(), false, "not one value"},
		"zoomed viewport":           {func() *geometry { g := linux(); g.VV[2] = 1.25; return g }(), false, "visual viewport"},
		"incomplete":                {&geometry{}, false, "could not be read"},
	}
	for name, c := range broken {
		p := append(geometryProblems(c.g), colorProblems(c.g, c.mac)...)
		if !strings.Contains(strings.Join(p, "; "), c.want) {
			t.Errorf("%s: problems %v, want one with %q", name, p, c.want)
		}
	}
	// A 30-bit screen without P3 is a macOS rule only.
	g := macAir()
	g.Media.P3 = false
	if p := colorProblems(g, false); len(p) > 0 {
		t.Errorf("non-mac: %v", p)
	}
}

// Frames share the page's screen and window, popups its screen.
func TestGeometryAgreement(t *testing.T) {
	top := geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{1600, 900, 1600, 813, 22, 47}, 2, 8, false)
	frame := geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{1600, 900, 300, 150, 22, 47}, 2, 8, false)
	popup := geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{1200, 800, 1200, 713, 44, 69}, 2, 8, false)
	if p, _ := geometryAgreement(top, []namedGeometry{{"frame", frame, true}, {"popup", popup, false}}); len(p) > 0 {
		t.Errorf("agreeing contexts: %v", p)
	}
	// A cross-site frame whose view size had not arrived: pending, not a mismatch.
	early := geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{0, 0, 0, 0, 0, 0}, 2, 8, false)
	if p, pending := geometryAgreement(top, []namedGeometry{{"cross frame", early, true}}); len(p) > 0 || len(pending) != 1 {
		t.Errorf("unsized frame: problems %v pending %v", p, pending)
	}
	other := geo([]int{1728, 1117, 1728, 1079, 0, 38, 24, 24}, []int{1600, 900, 300, 150, 22, 47}, 2, 8, false)
	moved := geo([]int{1920, 1080, 1920, 1055, 0, 25, 24, 24}, []int{1600, 900, 300, 150, 0, 25}, 2, 8, false)
	p, _ := geometryAgreement(top, []namedGeometry{{"frame A", other, true}, {"frame B", moved, true}, {"popup", nil, false}})
	if len(p) != 3 {
		t.Errorf("problems %v, want 3", p)
	}
}

// The default size of a built-in notch display names the model: its panel
// is wide-gamut, and a 16-inch MacBook Pro has no base chip.
func TestHardwareProblems(t *testing.T) {
	m4 := "ANGLE (Apple, ANGLE Metal Renderer: Apple M4, Unspecified Version)"
	m4pro := "ANGLE (Apple, ANGLE Metal Renderer: Apple M4 Pro, Unspecified Version)"
	pro16 := geo([]int{1728, 1117, 1728, 1079, 0, 38, 30, 30}, []int{1703, 1037, 1703, 950, 22, 60}, 2, 10, true)
	if p := hardwareProblems(pro16, m4pro); len(p) > 0 {
		t.Errorf("16-inch with M4 Pro: %v", p)
	}
	if p := hardwareProblems(pro16, m4); len(p) != 1 || !strings.Contains(p[0], "not an Apple M4") {
		t.Errorf("16-inch with M4: %v", p)
	}
	srgb := geo([]int{1512, 982, 1512, 944, 0, 38, 24, 24}, []int{1434, 918, 1434, 831, 22, 60}, 2, 8, false)
	if p := hardwareProblems(srgb, m4); len(p) != 1 || !strings.Contains(p[0], "14-inch MacBook Pro") {
		t.Errorf("14-inch at 24 bits: %v", p)
	}
	// The real 15-inch Air display in headless: 30 bits kept, CSS sRGB (a
	// colour tell, not a hardware one).
	air := geo([]int{1710, 1107, 1710, 993, 0, 34, 30, 30}, []int{1360, 860, 1360, 773, 22, 56}, 2, 8, false)
	if p := hardwareProblems(air, m4); len(p) > 0 {
		t.Errorf("15-inch Air: %v", p)
	}
	if !baseAppleChip.MatchString("Apple M1)") || baseAppleChip.MatchString("Apple M3 Max,") || baseAppleChip.MatchString("Intel Iris") {
		t.Error("baseAppleChip")
	}
}
