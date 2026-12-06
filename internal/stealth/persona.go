package stealth

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// PersonaVersion is the persona.json format this package writes.
const PersonaVersion = 1

// Geo policies (Persona.GeoPolicy): what a launch does when the exit
// location no longer matches the persona.
const (
	// GeoPolicyFollow re-derives time zone and language from the new location.
	GeoPolicyFollow = "follow"
	// GeoPolicyWarn keeps the persona and reports the mismatch (default).
	GeoPolicyWarn = "warn"
	// GeoPolicyStrict refuses to launch.
	GeoPolicyStrict = "strict"
)

// Persona is the stable identity of one profile. Fields that are empty leave
// the browser's own value in place (an empty Timezone means the host's zone).
type Persona struct {
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Pinned personas keep their location: they are never re-derived from a
	// new exit location.
	Pinned bool `json:"pinned"`
	// Engine is the browser engine the profile belongs to ("chrome").
	Engine string `json:"engine"`
	// Host records the machine and browser the persona was made with. It is
	// a record, not a claim: the user agent always comes from the real host
	// and binary at launch.
	Host PersonaHost `json:"host"`

	// Locale is the person's BCP 47 locale ("de-DE").
	Locale string `json:"locale,omitempty"`
	// AcceptLanguage is the language list in preference form, without
	// q-values ("de-DE,de,en-US,en"). It starts with Locale.
	AcceptLanguage string `json:"accept_language,omitempty"`
	// Timezone is an IANA zone name.
	Timezone string `json:"timezone,omitempty"`
	// Geo is where the person appears to be.
	Geo *GeoPoint `json:"geo,omitempty"`

	// Screen is the display, in CSS pixels as pages see it.
	Screen Screen `json:"screen"`
	// Window is the browser window, in CSS pixels, inside Screen's
	// available area.
	Window Window `json:"window"`

	// Proxy records the proxy the location was derived through. It is kept
	// for drift checks; the persona does not configure the proxy.
	Proxy *ProxyRecord `json:"proxy,omitempty"`
	// GeoPolicy is GeoPolicyFollow, GeoPolicyWarn or GeoPolicyStrict.
	GeoPolicy string `json:"geo_policy"`
	// Input makes this profile's motor behaviour distinct but stable.
	Input Input `json:"input"`

	// extra holds top-level fields this version does not know, so that a
	// file written by a newer version keeps them when it is saved again.
	extra map[string][]byte
}

// PersonaHost is the machine and browser a persona was made with.
type PersonaHost struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	ChromeMajor int    `json:"chrome_major,omitempty"`
}

// GeoPoint is the stored location.
type GeoPoint struct {
	Lat       *float64 `json:"lat,omitempty"`
	Lon       *float64 `json:"lon,omitempty"`
	AccuracyM int      `json:"accuracy_m,omitempty"`
	Source    string   `json:"source"`
	Country   string   `json:"country,omitempty"`
	City      string   `json:"city,omitempty"`
}

// Screen is a display in CSS pixels.
type Screen struct {
	Width       int `json:"width"`
	Height      int `json:"height"`
	AvailWidth  int `json:"avail_width"`
	AvailHeight int `json:"avail_height"`
	// AvailLeft and AvailTop place the available area (the menu bar on
	// macOS sits above it).
	AvailLeft  int     `json:"avail_left,omitempty"`
	AvailTop   int     `json:"avail_top,omitempty"`
	DPR        float64 `json:"dpr"`
	ColorDepth int     `json:"color_depth"`
	// Observed means the values were read from a real display and are
	// recorded, not imposed.
	Observed bool `json:"observed"`
}

// Window is a browser window in CSS pixels, positioned on the screen.
type Window struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	X      int `json:"x"`
	Y      int `json:"y"`
}

// ProxyRecord is the proxy a persona's location came through.
type ProxyRecord struct {
	Name      string    `json:"name,omitempty"`
	StickyID  string    `json:"sticky_id,omitempty"`
	ExitIP    string    `json:"exit_ip,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
}

// Input seeds a profile's humanized input.
type Input struct {
	// Seed drives every random choice for this profile, including the screen
	// and window picks. It is in [1, 2^53).
	Seed uint64 `json:"seed"`
	// SpeedFactor scales input timings (1 = nominal).
	SpeedFactor float64 `json:"speed_factor"`
	// WPM is the typing speed in words per minute.
	WPM int `json:"wpm"`
}

// DeriveOptions are the inputs to Derive besides the host.
type DeriveOptions struct {
	// Seed makes the derivation repeatable. Zero picks a random seed.
	Seed uint64
	// Now is the creation time. Zero means time.Now.
	Now time.Time
	// Engine is the browser engine. Empty means "chrome".
	Engine string
	// ChromeMajor is the browser's major version, recorded for drift checks.
	ChromeMajor int
	// Screen is the real display, when it is known (HostScreen, or read
	// from a headful browser). It is recorded as observed, and a headless
	// browser shows it too. Nil picks a common screen for the host OS (no
	// readable display, virtual displays).
	Screen *Screen
	// Geo is the location (supplied by the caller or a GeoProvider). Nil
	// keeps the host's own time zone and language.
	Geo *Geo
	// GeoPolicy is the drift policy. Empty means GeoPolicyWarn.
	GeoPolicy string
	// Pinned marks the location as fixed.
	Pinned bool
}

// Derive builds a persona for host. The same host and options (including
// Seed and Now) always give the same persona.
func Derive(host Host, o DeriveOptions) (*Persona, error) {
	if _, _, err := uaPlatforms(host.OS); err != nil {
		return nil, err
	}
	seed := o.Seed % (maxSeed + 1)
	if seed == 0 {
		seed = randomSeed()
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Second)
	p := &Persona{
		Version: PersonaVersion, CreatedAt: now, UpdatedAt: now, Pinned: o.Pinned,
		Engine:    o.Engine,
		Host:      PersonaHost{OS: host.OS, Arch: host.Arch, ChromeMajor: o.ChromeMajor},
		GeoPolicy: o.GeoPolicy,
	}
	if p.Engine == "" {
		p.Engine = "chrome"
	}
	if p.GeoPolicy == "" {
		p.GeoPolicy = GeoPolicyWarn
	}
	if o.Geo != nil {
		if err := p.setGeo(*o.Geo); err != nil {
			return nil, err
		}
	}
	in := newRNG(seed, "input")
	p.Input = Input{
		Seed:        seed,
		SpeedFactor: math.Round((0.85+0.3*in.float())*100) / 100,
		WPM:         in.between(45, 85),
	}
	if o.Screen != nil {
		p.Screen = *o.Screen
		p.Screen.Observed = true
		if p.Screen.AvailWidth == 0 && p.Screen.AvailHeight == 0 {
			p.Screen.AvailWidth, p.Screen.AvailHeight = p.Screen.Width, p.Screen.Height
		}
		if p.Screen.DPR == 0 {
			p.Screen.DPR = 1
		}
		if p.Screen.ColorDepth == 0 {
			p.Screen.ColorDepth = 24
		}
	} else {
		p.Screen = pickScreen(newRNG(seed, "screen"), host.OS)
	}
	p.Window = chooseWindow(newRNG(seed, "window"), p.Screen)
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// setGeo sets the location, time zone and language from g.
func (p *Persona) setGeo(g Geo) error {
	g, err := g.Normalize()
	if err != nil {
		return err
	}
	p.Timezone = g.Timezone
	p.Locale = g.Locale
	p.AcceptLanguage = ""
	if g.Locale != "" {
		p.AcceptLanguage = AcceptLanguage(g.Locale)
	}
	p.Geo = &GeoPoint{Lat: g.Lat, Lon: g.Lon, AccuracyM: g.AccuracyM, Source: g.Source, Country: g.Country, City: g.City}
	return nil
}

// Relocate moves the persona to a new location (the "follow" geo policy):
// time zone, language and the stored location are replaced. A pinned persona
// is never moved.
func (p *Persona) Relocate(g Geo, now time.Time) error {
	if p.Pinned {
		return action.New(CodePersonaInvalid, "the persona is pinned; its location is not re-derived",
			"Unpin it first, or reset the persona.")
	}
	q := *p
	if err := q.setGeo(g); err != nil {
		return err
	}
	q.UpdatedAt = now.UTC().Truncate(time.Second)
	if err := q.Validate(); err != nil {
		return err
	}
	*p = q
	return nil
}

// SetObservedScreen records the real display (read after a headful launch)
// and moves the window inside it if it no longer fits. The window is chosen
// again from the persona's seed only when needed.
func (p *Persona) SetObservedScreen(s Screen, now time.Time) error {
	s.Observed = true
	q := *p
	q.Screen = s
	if q.Screen.DPR == 0 {
		q.Screen.DPR = 1
	}
	if q.Screen.ColorDepth == 0 {
		q.Screen.ColorDepth = 24
	}
	if windowProblem(q.Window, q.Screen) != "" {
		q.Window = chooseWindow(newRNG(q.Input.Seed, "window"), q.Screen)
	}
	q.UpdatedAt = now.UTC().Truncate(time.Second)
	if err := q.Validate(); err != nil {
		return err
	}
	*p = q
	return nil
}

// CheckHost refuses a persona made on another operating system: applying it
// would make the browser claim an OS it does not run on.
func (p *Persona) CheckHost(h Host) error {
	if p.Host.OS != h.OS {
		return action.New(CodePersonaHostMismatch,
			fmt.Sprintf("the persona was made on %s but this host runs %s", p.Host.OS, h.OS),
			"A profile keeps its operating system. Reset the persona to derive one for this host.")
	}
	return nil
}

// ChromeChanged reports whether the browser's major version differs from the
// one the persona recorded. It is informational: nothing in the persona
// depends on the version, since the user agent always follows the real
// binary.
func (p *Persona) ChromeChanged(major int) bool {
	return p.Host.ChromeMajor != 0 && major != 0 && p.Host.ChromeMajor != major
}

// Screen tables for personas without an observed display: a session
// whose real display cannot be read before launch (Linux and Windows, a Mac
// without a window server session; see HostScreen). Sizes and weights follow
// common desktop resolutions per OS.
//
// A Mac persona is a Mac driving an external sRGB monitor (colour depth 24,
// menu bar above the available area, no notch), not a built-in display.
// Such a screen is shown by a headless browser, and headless Chrome reports
// 8 bits per colour and an sRGB gamut to CSS ((color: 8), (color-gamut:
// srgb), (dynamic-range: standard)) whatever its screen says; only
// screen.colorDepth follows the --screen-info switch. The built-in
// displays of current Macs are wide-gamut, so a real Chrome on one reports
// screen.colorDepth 30, (color: 10) and (color-gamut: p3): an invented
// built-in size contradicts itself in headless, and a notch laptop's size
// also names a model whose chip the page can compare with WebGL's renderer
// (a 16-inch MacBook Pro has no base M-series chip). Any Mac can drive an
// external monitor, and a Mac mini or Mac Studio always does. The menu bar
// of a display without a notch is 25 CSS pixels; the Dock is hidden (it
// would otherwise take its height off the bottom). A 2560x1440 monitor at
// ratio 1 is left out: a public fingerprint checker flagged it as masked.
type screenChoice struct {
	s      Screen
	weight int
}

var (
	pcScreens = []screenChoice{
		{Screen{Width: 1920, Height: 1080, DPR: 1, ColorDepth: 24}, 40},
		{Screen{Width: 1366, Height: 768, DPR: 1, ColorDepth: 24}, 20},
		{Screen{Width: 1536, Height: 864, DPR: 1, ColorDepth: 24}, 15},
		{Screen{Width: 1440, Height: 900, DPR: 1, ColorDepth: 24}, 13},
		{Screen{Width: 2560, Height: 1440, DPR: 1, ColorDepth: 24}, 12},
	}
	macScreens = []screenChoice{
		// A 4K monitor at its default "looks like 1920x1080".
		{Screen{Width: 1920, Height: 1080, AvailTop: macMenuBar, DPR: 2, ColorDepth: 24}, 45},
		// A full-HD monitor.
		{Screen{Width: 1920, Height: 1080, AvailTop: macMenuBar, DPR: 1, ColorDepth: 24}, 30},
		// A 4K monitor at "looks like 2560x1440".
		{Screen{Width: 2560, Height: 1440, AvailTop: macMenuBar, DPR: 2, ColorDepth: 24}, 25},
	}
)

// macMenuBar is the height of the macOS menu bar on a display without a
// notch, in CSS pixels, as Chrome reports it (screen.availTop).
const macMenuBar = 25

// windowsTaskbar is the height of the Windows taskbar below the available
// area.
const windowsTaskbar = 48

func pickScreen(r *rng, os string) Screen {
	table := pcScreens
	if os == OSMacOS {
		table = macScreens
	}
	weights := make([]int, len(table))
	for i, c := range table {
		weights[i] = c.weight
	}
	s := table[r.weighted(weights)].s
	s.AvailWidth = s.Width - s.AvailLeft
	s.AvailHeight = s.Height - s.AvailTop
	if os == OSWindows {
		s.AvailHeight -= windowsTaskbar
	}
	return s
}

// Window sizes automation tools use by default; a window of exactly this size
// stands out.
var bannedWindows = [][2]int{{800, 600}, {1280, 720}, {1920, 1080}, {1024, 768}}

func bannedWindow(w, h int) bool {
	for _, b := range bannedWindows {
		if b[0] == w && b[1] == h {
			return true
		}
	}
	return false
}

// commonWindows are window sizes people use.
var commonWindows = [][2]int{
	{1280, 800}, {1366, 700}, {1440, 820}, {1536, 790}, {1600, 900}, {1680, 960},
	{1200, 800}, {1360, 860}, {1280, 960}, {1500, 860}, {1720, 1000},
}

// minWindow is the smallest window chooseWindow makes, if the screen allows.
const minWindow = 640

// A headless browser is never given a window position (see
// Identity.Launch), so Chrome puts its window at its default place: this far
// right of and below the top-left corner of the screen's available area.
// Elsewhere that is WindowSizer::kWindowTilePixels (10) in Chromium's
// chrome/browser/ui/window_sizer, as measured on Linux; on macOS Chrome
// cascades new windows from 22 (measured). windowFitMargin is the largest
// of these: a window that fits inside the available area from there fits
// from any of them, so a persona's window is right whichever applies.
const (
	windowOffsetMac   = 22
	windowOffsetOther = 10
	windowFitMargin   = 22
)

// headlessWindowOffset is the default place's offset on os.
func headlessWindowOffset(os string) int {
	if os == OSMacOS {
		return windowOffsetMac
	}
	return windowOffsetOther
}

// chooseWindow picks a window inside the screen's available area: either
// nearly maximized (the available size minus up to 80 px) or a common size
// that fits, placed near the top-left of the available area. It is small
// enough to fit inside the available area from Chrome's default place too
// (windowFitMargin), where a headless browser puts it. It never returns a
// well-known automation size.
func chooseWindow(r *rng, s Screen) Window {
	maxW := max(s.AvailWidth-windowFitMargin, min(s.AvailWidth, 200))
	maxH := max(s.AvailHeight-windowFitMargin, min(s.AvailHeight, 200))
	var w, h int
	var fits [][2]int
	for _, c := range commonWindows {
		if c[0] <= maxW && c[1] <= maxH {
			fits = append(fits, c)
		}
	}
	if len(fits) > 0 && r.intn(2) == 0 {
		c := fits[r.intn(len(fits))]
		w, h = c[0], c[1]
	} else {
		w = maxW - r.between(0, 80)
		h = maxH - r.between(0, 80)
	}
	w = max(min(w, maxW), min(minWindow, maxW))
	h = max(min(h, maxH), min(minWindow, maxH))
	for bannedWindow(w, h) {
		h -= r.between(10, 40)
	}
	x := s.AvailLeft + r.between(0, min(60, s.AvailWidth-w))
	y := s.AvailTop + r.between(0, min(40, s.AvailHeight-h))
	return Window{Width: w, Height: h, X: x, Y: y}
}

// headlessWindow is the window a headless browser on os shows for w on s:
// at Chrome's default place there (headlessWindowOffset), since a headless
// launch gives no position, and shrunk to fit inside the available area from
// any default place (windowFitMargin; a persona stored before windows were
// chosen that way can be larger). A real Chrome never opens a window that
// reaches past the available area. Only the size is certain: the place is
// where Chrome is expected to put it.
func headlessWindow(w Window, s Screen, os string) Window {
	off := headlessWindowOffset(os)
	w.X, w.Y = s.AvailLeft+off, s.AvailTop+off
	w.Width = max(min(w.Width, s.AvailWidth-windowFitMargin), 1)
	w.Height = max(min(w.Height, s.AvailHeight-windowFitMargin), 1)
	for bannedWindow(w.Width, w.Height) {
		w.Height -= 16
	}
	return w
}

var engineName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Validate checks that the persona is complete and consistent: known
// version, a real OS, a canonical locale with a matching language list, a real
// time zone, a plausible screen, and a window inside the screen's available
// area that is not a well-known automation size.
func (p *Persona) Validate() error {
	if err := p.validate(); err != nil {
		return action.Wrap(err, CodePersonaInvalid, "invalid persona: "+err.Error(),
			"Fix the value, or reset the persona so a consistent one is derived.")
	}
	return nil
}

func (p *Persona) validate() error {
	switch {
	case p.Version < 1:
		return errors.New("missing version")
	case p.Version > PersonaVersion:
		return fmt.Errorf("version %d is newer than this program understands (%d)", p.Version, PersonaVersion)
	case p.CreatedAt.IsZero():
		return errors.New("missing created_at")
	case p.UpdatedAt.Before(p.CreatedAt):
		return errors.New("updated_at is before created_at")
	case !engineName.MatchString(p.Engine):
		return fmt.Errorf("engine %q is not a valid engine name", p.Engine)
	}
	if _, _, err := uaPlatforms(p.Host.OS); err != nil {
		return fmt.Errorf("host os %q is not one of macos, linux, windows", p.Host.OS)
	}
	if p.Host.Arch == "" {
		return errors.New("missing host arch")
	}
	if p.Host.ChromeMajor < 0 {
		return errors.New("negative chrome_major")
	}
	if p.Locale != "" {
		c, err := BrowserLocale(p.Locale)
		if err != nil {
			return err
		}
		if c != p.Locale {
			return fmt.Errorf("locale %q is not in browser form %q", p.Locale, c)
		}
	}
	if err := checkAcceptLanguage(p.AcceptLanguage, p.Locale); err != nil {
		return err
	}
	if p.Timezone != "" {
		if err := CheckTimezone(p.Timezone); err != nil {
			return err
		}
	}
	if p.Geo != nil {
		g := Geo{Timezone: "UTC", Country: p.Geo.Country, Lat: p.Geo.Lat, Lon: p.Geo.Lon, AccuracyM: p.Geo.AccuracyM}
		if _, err := g.Normalize(); err != nil {
			var ae *action.Error
			if errors.As(err, &ae) {
				return errors.New("geo: " + ae.Message)
			}
			return err
		}
		if p.Geo.Source == "" {
			return errors.New("geo: missing source")
		}
	}
	if err := checkScreen(p.Screen); err != nil {
		return err
	}
	if msg := windowProblem(p.Window, p.Screen); msg != "" {
		return errors.New(msg)
	}
	switch p.GeoPolicy {
	case GeoPolicyFollow, GeoPolicyWarn, GeoPolicyStrict:
	default:
		return fmt.Errorf("geo_policy %q is not follow, warn or strict", p.GeoPolicy)
	}
	in := p.Input
	switch {
	case in.Seed < 1 || in.Seed > maxSeed:
		return fmt.Errorf("input seed %d is outside [1, 2^53)", in.Seed)
	case math.IsNaN(in.SpeedFactor) || in.SpeedFactor < 0.5 || in.SpeedFactor > 2:
		return fmt.Errorf("input speed_factor %v is outside [0.5, 2]", in.SpeedFactor)
	case in.WPM < 10 || in.WPM > 200:
		return fmt.Errorf("input wpm %d is outside [10, 200]", in.WPM)
	}
	return nil
}

func checkScreen(s Screen) error {
	switch {
	case s.Width < 320 || s.Height < 320 || s.Width > 16384 || s.Height > 16384:
		return fmt.Errorf("screen %dx%d is not a plausible display", s.Width, s.Height)
	case s.AvailLeft < 0 || s.AvailTop < 0 || s.AvailWidth < 1 || s.AvailHeight < 1 ||
		s.AvailLeft+s.AvailWidth > s.Width || s.AvailTop+s.AvailHeight > s.Height:
		return fmt.Errorf("screen available area %dx%d at %d,%d does not fit the %dx%d screen",
			s.AvailWidth, s.AvailHeight, s.AvailLeft, s.AvailTop, s.Width, s.Height)
	case math.IsNaN(s.DPR) || s.DPR < 0.5 || s.DPR > 4:
		return fmt.Errorf("screen dpr %v is outside [0.5, 4]", s.DPR)
	}
	switch s.ColorDepth {
	case 24, 30, 32, 48:
	default:
		return fmt.Errorf("screen color_depth %d is not 24, 30, 32 or 48", s.ColorDepth)
	}
	return nil
}

// windowProblem describes why w does not belong on s, or returns "".
func windowProblem(w Window, s Screen) string {
	switch {
	case w.Width < 200 || w.Height < 200:
		return fmt.Sprintf("window %dx%d is too small", w.Width, w.Height)
	case w.X < s.AvailLeft || w.Y < s.AvailTop ||
		w.X+w.Width > s.AvailLeft+s.AvailWidth || w.Y+w.Height > s.AvailTop+s.AvailHeight:
		return fmt.Sprintf("window %dx%d at %d,%d is not inside the screen's available area %dx%d at %d,%d",
			w.Width, w.Height, w.X, w.Y, s.AvailWidth, s.AvailHeight, s.AvailLeft, s.AvailTop)
	case bannedWindow(w.Width, w.Height):
		return fmt.Sprintf("window %dx%d is a well-known automation default", w.Width, w.Height)
	}
	return ""
}
