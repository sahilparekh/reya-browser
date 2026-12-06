package stealth

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

var (
	testNow  = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	macHost  = Host{OS: OSMacOS, Arch: "arm64", OSVersion: "26.6.2"}
	linuxPC  = Host{OS: OSLinux, Arch: "amd64", OSVersion: "6.8.0"}
	berlinGe = &Geo{Timezone: "Europe/Berlin", Locale: "de-DE", City: "Berlin", Lat: ptr(52.52), Lon: ptr(13.40), AccuracyM: 1500}
)

func ptr[T any](v T) *T { return &v }

func derive(t *testing.T, h Host, o DeriveOptions) *Persona {
	t.Helper()
	if o.Now.IsZero() {
		o.Now = testNow
	}
	p, err := Derive(h, o)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustMarshal(t *testing.T, p *Persona) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDeriveIsDeterministic(t *testing.T) {
	for _, h := range []Host{macHost, linuxPC, {OS: OSWindows, Arch: "amd64"}} {
		a := derive(t, h, DeriveOptions{Seed: 7, Geo: berlinGe, ChromeMajor: 158})
		b := derive(t, h, DeriveOptions{Seed: 7, Geo: berlinGe, ChromeMajor: 158})
		if mustMarshal(t, a) != mustMarshal(t, b) {
			t.Errorf("%s: same inputs, different personas:\n%s\n%s", h.OS, mustMarshal(t, a), mustMarshal(t, b))
		}
		c := derive(t, h, DeriveOptions{Seed: 8, Geo: berlinGe, ChromeMajor: 158})
		if a.Input == c.Input {
			t.Errorf("%s: different seeds gave the same input profile", h.OS)
		}
	}
}

func TestDeriveFields(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 7, Geo: berlinGe, ChromeMajor: 158})
	if p.Version != PersonaVersion || !p.CreatedAt.Equal(testNow) || !p.UpdatedAt.Equal(testNow) || p.Engine != "chrome" ||
		p.Host != (PersonaHost{OS: OSMacOS, Arch: "arm64", ChromeMajor: 158}) || p.GeoPolicy != GeoPolicyWarn || p.Pinned {
		t.Errorf("header %+v", p)
	}
	if p.Locale != "de-DE" || p.AcceptLanguage != "de-DE,de,en-US,en" || p.Timezone != "Europe/Berlin" {
		t.Errorf("location %q %q %q", p.Locale, p.AcceptLanguage, p.Timezone)
	}
	if p.Geo == nil || p.Geo.Country != "DE" || p.Geo.City != "Berlin" || *p.Geo.Lat != 52.52 || p.Geo.Source != GeoManual {
		t.Errorf("geo %+v", p.Geo)
	}
	if p.Screen.ColorDepth != 24 || p.Screen.AvailTop != macMenuBar || p.Screen.Observed {
		t.Errorf("a Mac persona has an sRGB external monitor with a menu bar: %+v", p.Screen)
	}
	if p.Input.Seed != 7 || p.Input.SpeedFactor < 0.85 || p.Input.SpeedFactor > 1.15 || p.Input.WPM < 45 || p.Input.WPM > 85 {
		t.Errorf("input %+v", p.Input)
	}
	lin := derive(t, linuxPC, DeriveOptions{Seed: 7})
	if lin.Screen.DPR != 1 || lin.Screen.ColorDepth != 24 || lin.Screen.AvailHeight != lin.Screen.Height {
		t.Errorf("linux screen %+v", lin.Screen)
	}
	// Without a location the host's own zone and language stay in effect.
	if lin.Locale != "" || lin.AcceptLanguage != "" || lin.Timezone != "" || lin.Geo != nil {
		t.Errorf("no geo: %+v", lin)
	}
	win := derive(t, Host{OS: OSWindows, Arch: "amd64"}, DeriveOptions{Seed: 7})
	if win.Screen.AvailHeight != win.Screen.Height-windowsTaskbar {
		t.Errorf("windows screen %+v", win.Screen)
	}
}

func TestDeriveRandomSeed(t *testing.T) {
	a := derive(t, macHost, DeriveOptions{})
	b := derive(t, macHost, DeriveOptions{})
	if a.Input.Seed == 0 || a.Input.Seed > maxSeed || a.Input.Seed == b.Input.Seed {
		t.Errorf("seeds %d %d", a.Input.Seed, b.Input.Seed)
	}
	if big := derive(t, macHost, DeriveOptions{Seed: 1 << 60}); big.Input.Seed > maxSeed || big.Input.Seed == 0 {
		t.Errorf("seed %d not reduced into range", big.Input.Seed)
	}
}

// Locale, language list and zone for a handful of places; the country comes
// from the locale's region when it is not given.
func TestDeriveLocations(t *testing.T) {
	tests := []struct {
		geo                  Geo
		locale, al, tz, ctry string
	}{
		{Geo{Timezone: "Europe/Berlin", Locale: "de-DE"}, "de-DE", "de-DE,de,en-US,en", "Europe/Berlin", "DE"},
		{Geo{Timezone: "Europe/Zurich", Locale: "de_CH"}, "de-CH", "de-CH,de,en-US,en", "Europe/Zurich", "CH"},
		{Geo{Timezone: "America/Los_Angeles", Locale: "en-US", Lat: ptr(34.05), Lon: ptr(-118.24)}, "en-US", "en-US,en", "America/Los_Angeles", "US"},
		{Geo{Timezone: "Asia/Kolkata", Locale: "en-IN"}, "en-IN", "en-IN,en-US,en", "Asia/Kolkata", "IN"},
		{Geo{Timezone: "Asia/Tokyo", Locale: "ja-JP"}, "ja-JP", "ja-JP,ja,en-US,en", "Asia/Tokyo", "JP"},
		{Geo{Timezone: "America/Sao_Paulo", Locale: "pt-BR"}, "pt-BR", "pt-BR,pt,en-US,en", "America/Sao_Paulo", "BR"},
		{Geo{Timezone: "Asia/Tokyo"}, "", "", "Asia/Tokyo", ""},
		{Geo{Locale: "fr", Country: "be"}, "fr", "fr,en-US,en", "", "BE"},
	}
	for _, tt := range tests {
		p := derive(t, linuxPC, DeriveOptions{Seed: 3, Geo: &tt.geo})
		ctry := ""
		if p.Geo != nil {
			ctry = p.Geo.Country
		}
		if p.Locale != tt.locale || p.AcceptLanguage != tt.al || p.Timezone != tt.tz || ctry != tt.ctry {
			t.Errorf("%+v: %q %q %q %q", tt.geo, p.Locale, p.AcceptLanguage, p.Timezone, ctry)
		}
	}
}

func TestDeriveRefusesBadInput(t *testing.T) {
	bad := []DeriveOptions{
		{Geo: &Geo{}},
		{Geo: &Geo{Timezone: "Mars/Base"}},
		{Geo: &Geo{Locale: "klingon-language"}},
		{Geo: &Geo{Timezone: "UTC", Lat: ptr(91.0), Lon: ptr(0.0)}},
		{Geo: &Geo{Timezone: "UTC", Lat: ptr(10.0)}},
		{Geo: &Geo{Timezone: "UTC", Country: "DEU"}},
		{GeoPolicy: "sometimes"},
		{Engine: "Chrome Browser"},
		{Screen: &Screen{Width: 100, Height: 100}},
	}
	for _, o := range bad {
		if o.Geo != nil && o.Geo.Timezone == "Mars/Base" && systemZones().root == "" {
			continue // only the form is checked without a time zone database
		}
		o.Now = testNow
		if _, err := Derive(macHost, o); err == nil {
			t.Errorf("%+v accepted", o)
		} else if c := action.CodeOf(err); c != CodeGeoInvalid && c != CodePersonaInvalid {
			t.Errorf("%+v: code %s", o, c)
		}
	}
	if _, err := Derive(Host{OS: "plan9"}, DeriveOptions{}); err == nil {
		t.Error("unknown OS accepted")
	}
}

func TestDeriveObservedScreen(t *testing.T) {
	display := Screen{Width: 1710, Height: 1107, AvailWidth: 1710, AvailHeight: 993, AvailTop: 34, DPR: 2, ColorDepth: 30}
	p := derive(t, macHost, DeriveOptions{Seed: 9, Screen: &display})
	if !p.Screen.Observed || p.Screen.Width != 1710 || p.Screen.AvailTop != 34 {
		t.Errorf("screen %+v", p.Screen)
	}
	if msg := windowProblem(p.Window, p.Screen); msg != "" {
		t.Error(msg)
	}
	// Minimal input: available area and colour default sensibly.
	q := derive(t, linuxPC, DeriveOptions{Seed: 9, Screen: &Screen{Width: 1280, Height: 1024}})
	if q.Screen.AvailWidth != 1280 || q.Screen.AvailHeight != 1024 || q.Screen.DPR != 1 || q.Screen.ColorDepth != 24 {
		t.Errorf("screen %+v", q.Screen)
	}
}

// The window chooser across many seeds and every screen in the tables (plus
// small and odd ones): never an automation default, always inside the
// available area, the same for the same seed.
func TestChooseWindow(t *testing.T) {
	var screens []Screen
	for _, os := range []string{OSMacOS, OSLinux, OSWindows} {
		table := pcScreens
		if os == OSMacOS {
			table = macScreens
		}
		for i := range table {
			s := table[i].s
			s.AvailWidth, s.AvailHeight = s.Width-s.AvailLeft, s.Height-s.AvailTop
			screens = append(screens, s)
		}
	}
	screens = append(screens,
		Screen{Width: 1280, Height: 720, AvailWidth: 1280, AvailHeight: 720, DPR: 1, ColorDepth: 24},
		Screen{Width: 800, Height: 600, AvailWidth: 800, AvailHeight: 600, DPR: 1, ColorDepth: 24},
		Screen{Width: 1920, Height: 1080, AvailWidth: 1920, AvailHeight: 1080, DPR: 1, ColorDepth: 24},
		Screen{Width: 1024, Height: 768, AvailWidth: 1024, AvailHeight: 728, AvailLeft: 0, DPR: 1, ColorDepth: 24},
		Screen{Width: 3840, Height: 2160, AvailWidth: 3790, AvailHeight: 2160, AvailLeft: 50, DPR: 1, ColorDepth: 24},
	)
	for _, s := range screens {
		for seed := uint64(1); seed <= 10000; seed++ {
			w := chooseWindow(newRNG(seed, "window"), s)
			if msg := windowProblem(w, s); msg != "" {
				t.Fatalf("seed %d screen %+v: %s", seed, s, msg)
			}
			if seed%997 == 0 && chooseWindow(newRNG(seed, "window"), s) != w {
				t.Fatalf("seed %d: not deterministic", seed)
			}
		}
	}
}

func TestPickScreenFollowsWeights(t *testing.T) {
	counts := map[int]int{}
	for seed := uint64(1); seed <= 20000; seed++ {
		counts[pickScreen(newRNG(seed, "screen"), OSLinux).Width]++
	}
	if counts[1920] < counts[1366] || counts[1366] < counts[2560] || len(counts) != len(pcScreens) {
		t.Errorf("distribution %v", counts)
	}
}

func TestValidateRejects(t *testing.T) {
	base := func() *Persona { return derive(t, macHost, DeriveOptions{Seed: 11, Geo: berlinGe}) }
	mutations := map[string]func(p *Persona){
		"no version":     func(p *Persona) { p.Version = 0 },
		"newer version":  func(p *Persona) { p.Version = PersonaVersion + 1 },
		"no created":     func(p *Persona) { p.CreatedAt = time.Time{} },
		"updated first":  func(p *Persona) { p.UpdatedAt = p.CreatedAt.Add(-time.Hour) },
		"engine":         func(p *Persona) { p.Engine = "" },
		"os":             func(p *Persona) { p.Host.OS = "darwin" },
		"arch":           func(p *Persona) { p.Host.Arch = "" },
		"major":          func(p *Persona) { p.Host.ChromeMajor = -1 },
		"locale":         func(p *Persona) { p.Locale = "de_DE" },
		"al mismatch":    func(p *Persona) { p.AcceptLanguage = "fr-FR,fr" },
		"al without":     func(p *Persona) { p.Locale = ""; p.AcceptLanguage = "de-DE" },
		"locale without": func(p *Persona) { p.AcceptLanguage = "" },
		"timezone":       func(p *Persona) { p.Timezone = "Local" },
		"geo lat":        func(p *Persona) { p.Geo.Lat = ptr(-100.0) },
		"geo half":       func(p *Persona) { p.Geo.Lon = nil },
		"geo source":     func(p *Persona) { p.Geo.Source = "" },
		"geo country":    func(p *Persona) { p.Geo.Country = "Germany" },
		"screen small":   func(p *Persona) { p.Screen.Width = 100 },
		"avail too wide": func(p *Persona) { p.Screen.AvailWidth = p.Screen.Width + 1 },
		"avail offset":   func(p *Persona) { p.Screen.AvailTop = p.Screen.Height },
		"dpr":            func(p *Persona) { p.Screen.DPR = 0 },
		"color":          func(p *Persona) { p.Screen.ColorDepth = 16 },
		"window outside": func(p *Persona) { p.Window.X = p.Screen.AvailWidth },
		"window above":   func(p *Persona) { p.Window.Y = 0 },
		"window too big": func(p *Persona) { p.Window.Height = p.Screen.Height },
		"window default": func(p *Persona) {
			p.Screen = Screen{Width: 1920, Height: 1200, AvailWidth: 1920, AvailHeight: 1200, DPR: 1, ColorDepth: 24}
			p.Window = Window{Width: 1280, Height: 720, X: 10, Y: 10}
		},
		"window tiny": func(p *Persona) { p.Window.Width = 100 },
		"geo policy":  func(p *Persona) { p.GeoPolicy = "" },
		"seed":        func(p *Persona) { p.Input.Seed = 0 },
		"seed big":    func(p *Persona) { p.Input.Seed = maxSeed + 1 },
		"speed":       func(p *Persona) { p.Input.SpeedFactor = 3 },
		"wpm":         func(p *Persona) { p.Input.WPM = 0 },
	}
	if err := base().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range mutations {
		p := base()
		mut(p)
		err := p.Validate()
		if action.CodeOf(err) != CodePersonaInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRelocate(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 5, Geo: berlinGe})
	later := testNow.Add(time.Hour)
	if err := p.Relocate(Geo{Timezone: "Asia/Tokyo", Locale: "ja-JP"}, later); err != nil {
		t.Fatal(err)
	}
	if p.Timezone != "Asia/Tokyo" || p.Locale != "ja-JP" || p.AcceptLanguage != "ja-JP,ja,en-US,en" || p.Geo.Country != "JP" ||
		!p.UpdatedAt.Equal(later) || !p.CreatedAt.Equal(testNow) {
		t.Errorf("%+v", p)
	}
	// A zone no database knows is refused wherever a database can be read (the system's, or
	// Go's own as on Windows), and a refused relocation changes nothing.
	before := mustMarshal(t, p)
	err := p.Relocate(Geo{Timezone: "Nowhere/Land"}, later)
	switch {
	case err == nil && (systemZones().root != "" || goTZData()):
		t.Error("bad zone accepted")
	case err != nil && mustMarshal(t, p) != before:
		t.Error("a failed relocation changed the persona")
	}
	pinned := derive(t, macHost, DeriveOptions{Seed: 5, Geo: berlinGe, Pinned: true})
	if err := pinned.Relocate(Geo{Timezone: "Asia/Tokyo"}, later); err == nil || pinned.Timezone != "Europe/Berlin" {
		t.Errorf("pinned persona moved: %v %s", err, pinned.Timezone)
	}
}

func TestSetObservedScreen(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 5})
	w := p.Window
	big := Screen{Width: 2560, Height: 1440, AvailWidth: 2560, AvailHeight: 1415, AvailTop: 25, DPR: 2, ColorDepth: 30}
	if err := p.SetObservedScreen(big, testNow); err != nil {
		t.Fatal(err)
	}
	if !p.Screen.Observed || p.Window != w {
		t.Errorf("a window that still fits must stay: %+v %+v", p.Screen, p.Window)
	}
	small := Screen{Width: 1280, Height: 800, AvailWidth: 1280, AvailHeight: 775, AvailTop: 25}
	if err := p.SetObservedScreen(small, testNow); err != nil {
		t.Fatal(err)
	}
	if msg := windowProblem(p.Window, p.Screen); msg != "" || p.Screen.DPR != 1 || p.Screen.ColorDepth != 24 {
		t.Errorf("%s %+v", msg, p.Screen)
	}
	if err := p.SetObservedScreen(Screen{Width: 10, Height: 10}, testNow); err == nil || p.Screen.Width != 1280 {
		t.Errorf("bad screen: %v %+v", err, p.Screen)
	}
}

func TestCheckHostAndDrift(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 5, ChromeMajor: 158})
	if err := p.CheckHost(Host{OS: OSMacOS, Arch: "amd64"}); err != nil {
		t.Errorf("same OS refused: %v", err)
	}
	if err := p.CheckHost(linuxPC); action.CodeOf(err) != CodePersonaHostMismatch || !strings.Contains(err.Error(), "macos") {
		t.Errorf("other OS: %v", err)
	}
	if p.ChromeChanged(158) || !p.ChromeChanged(159) || p.ChromeChanged(0) {
		t.Error("ChromeChanged")
	}
}

// Every persona screen and window, over all operating systems and many
// seeds, keeps the invariants a page can cross-check: the available area
// inside the screen; a colour depth headless Chrome can show without
// contradicting CSS (24: it reports (color: 8) and sRGB whatever its screen
// says) for every invented screen; a Mac screen with the menu bar of a display without a notch and
// a whole ratio; a window inside the available area both where the persona
// puts it and from Chrome's default place, where a headless browser puts it
// (headlessWindow then leaves it as it is); never an automation size.
func TestPersonaScreenInvariants(t *testing.T) {
	// Built-in notch MacBook displays at their default size: a synthetic
	// Mac screen must not be one (they are wide-gamut, which headless
	// cannot show, and they name a model whose chip the page can see).
	notch := map[[2]int]bool{{1470, 956}: true, {1710, 1107}: true, {1512, 982}: true, {1728, 1117}: true}
	hosts := []Host{macHost, linuxPC, {OS: OSWindows, Arch: "amd64"}}
	for _, h := range hosts {
		seen := map[[3]int]bool{}
		for seed := uint64(1); seed <= 3000; seed++ {
			p := derive(t, h, DeriveOptions{Seed: seed})
			s, w := p.Screen, p.Window
			where := func(msg string, a ...any) {
				t.Helper()
				t.Fatalf("%s seed %d screen %+v window %+v: %s", h.OS, seed, s, w, fmt.Sprintf(msg, a...))
			}
			seen[[3]int{s.Width, s.Height, int(s.DPR)}] = true
			if err := checkScreen(s); err != nil {
				where("%v", err)
			}
			if s.ColorDepth != 24 {
				where("colour depth %d", s.ColorDepth)
			}
			if s.DPR != math.Round(s.DPR) {
				where("fractional ratio")
			}
			switch h.OS {
			case OSMacOS:
				if s.AvailTop != macMenuBar || s.AvailLeft != 0 || s.AvailWidth != s.Width || s.AvailHeight != s.Height-macMenuBar {
					where("a Mac screen has the menu bar above its available area and nothing else")
				}
				if notch[[2]int{s.Width, s.Height}] {
					where("a built-in notch display")
				}
			case OSWindows:
				if s.AvailHeight != s.Height-windowsTaskbar || s.AvailTop != 0 {
					where("a Windows screen has the taskbar below its available area")
				}
			default:
				if s.AvailHeight != s.Height || s.AvailTop != 0 {
					where("a Linux screen is all available")
				}
			}
			if msg := windowProblem(w, s); msg != "" {
				where("%s", msg)
			}
			hw := headlessWindow(w, headlessScreen(s), h.OS)
			if hw.Width != w.Width || hw.Height != w.Height {
				where("headless shrinks the window to %dx%d", hw.Width, hw.Height)
			}
			if msg := windowProblem(hw, s); msg != "" {
				where("headless: %s", msg)
			}
		}
		table := pcScreens
		if h.OS == OSMacOS {
			table = macScreens
		}
		if len(seen) != len(table) {
			t.Errorf("%s: %d of %d screens drawn: %v", h.OS, len(seen), len(table), seen)
		}
	}
}

// A stored persona whose window would reach outside the available area from
// Chrome's default place (chosen before windows were fitted to it) is shown
// shrunk in headless mode; one that fits keeps its size.
func TestHeadlessWindow(t *testing.T) {
	s := Screen{Width: 1728, Height: 1117, AvailWidth: 1728, AvailHeight: 1079, AvailTop: 38, DPR: 2, ColorDepth: 30}
	for _, c := range []struct{ in, want Window }{
		{Window{Width: 1728, Height: 1079, X: 0, Y: 38}, Window{Width: 1706, Height: 1057, X: 22, Y: 60}},
		{Window{Width: 1703, Height: 1037, X: 10, Y: 50}, Window{Width: 1703, Height: 1037, X: 22, Y: 60}},
		{Window{Width: 1280, Height: 800, X: 30, Y: 40}, Window{Width: 1280, Height: 800, X: 22, Y: 60}},
	} {
		got := headlessWindow(c.in, s, OSMacOS)
		if got != c.want {
			t.Errorf("headlessWindow(%+v) = %+v, want %+v", c.in, got, c.want)
		}
		if msg := windowProblem(got, s); msg != "" {
			t.Error(msg)
		}
	}
	// An automation size is never the result of shrinking.
	small := Screen{Width: 1302, Height: 742, AvailWidth: 1302, AvailHeight: 742, DPR: 1, ColorDepth: 24}
	if got := headlessWindow(Window{Width: 1300, Height: 800}, small, OSLinux); bannedWindow(got.Width, got.Height) || got.Width != 1280 || got.Height != 704 {
		t.Errorf("shrunk to %+v", got)
	}
	// The identity applies it: Launch's window and Persona's are the fitted one.
	p := derive(t, macHost, DeriveOptions{Seed: 3})
	p.Screen, p.Window = s, Window{Width: 1728, Height: 1079, X: 0, Y: 38}
	id := identity(t, p, Runtime{Host: macHost, Headless: true})
	if l := id.Launch(); l.Window.Width != 1706 || l.Window.Height != 1057 || id.Persona().Window.Y != 60 {
		t.Errorf("launch window %+v, persona %+v", l.Window, id.Persona().Window)
	}
	if hs := id.HeadlessScreen(); hs.ColorDepth != 30 || hs.Width != 1728 {
		t.Errorf("headless screen %+v", hs)
	}
	headful := identity(t, p, Runtime{Host: macHost})
	if w := headful.Persona().Window; w != p.Window {
		t.Errorf("headful window %+v changed", w)
	}
}
