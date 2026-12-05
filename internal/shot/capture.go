package shot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"slices"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Scope is what a capture covers.
type Scope string

// Scopes.
const (
	ScopeViewport Scope = "viewport" // the visible part of the page (the default)
	ScopeFull     Scope = "full"     // the whole document, up to MaxFullHeight
	ScopeElement  Scope = "element"  // one element (Element) or area (Area), padded
)

// Format is an image encoding.
type Format string

// Formats. PNG and JPEG are encoded in Go when the image has to be
// changed (masked, stitched or resized). WebP is only ever encoded by the
// browser: it is returned only when the browser's image can be passed on
// untouched, and otherwise JPEG is returned instead (see Image.Notes).
const (
	PNG  Format = "png"
	JPEG Format = "jpeg"
	WebP Format = "webp"
)

// HiddenPolicy says what to do with a tab in the background of its window.
//
// What Chrome does: a headless browser renders every tab, so a hidden tab
// is captured normally (measured: a few tens of milliseconds). A headed
// browser stops producing frames for a tab that is not shown, and
// Page.captureScreenshot then waits until the tab is shown again, which can
// be forever.
type HiddenPolicy int

const (
	// HiddenTry captures anyway, bounded by Timeout. If the capture times
	// out and the tab is hidden, the error is TAB_HIDDEN. Right for
	// headless browsers.
	HiddenTry HiddenPolicy = iota
	// HiddenRefuse checks first and fails at once with TAB_HIDDEN when the
	// tab is hidden (needs Worlds). Right for headed browsers.
	HiddenRefuse
)

// Defaults.
const (
	DefaultQuality       = 80
	DefaultMaxFullHeight = 16384.0 // CSS pixels
	DefaultMaxPixels     = 32 << 20
	DefaultAttempts      = 3
	DefaultTimeout       = 10 * time.Second
	DefaultElementPad    = 4.0 // CSS pixels around an element capture

	// moveTolerance is how far (CSS pixels) an area may shift between two
	// measurements and still count as not moved.
	moveTolerance = 0.5
)

// minScale is the smallest browser-side scale planCapture uses.
const minScale = 1e-3

// maxDecodePixels caps any image decoded here, whatever the options say.
const maxDecodePixels = 256 << 20

// tileDevicePixels is the tallest strip captured in one call: Chrome
// fails or returns blank images beyond its texture size limit (16384
// device pixels), so this leaves room for a misjudged pixel ratio. A
// variable so tests can force strips.
var tileDevicePixels = 8192.0

// Options configures Capture.
type Options struct {
	Scope Scope
	// Element is the element to capture with ScopeElement (it may be in a
	// cross-site frame). Area may be given instead: a rectangle in page
	// coordinates.
	Element *Field
	Area    *Rect
	// Padding is added around Element or Area, in CSS pixels. Zero means
	// DefaultElementPad; negative means none.
	Padding float64

	// Format of the result. Empty means JPEG for viewport and full page,
	// PNG for an element.
	Format Format
	// Quality for JPEG and WebP, 1..100. Zero means DefaultQuality.
	Quality int
	// MaxWidth and MaxHeight cap the result's size in pixels; MaxDim caps
	// its longer side. The image is scaled down (aspect kept) to fit.
	// Zero means no cap.
	MaxWidth, MaxHeight, MaxDim int
	// MaxBytes caps the encoded size: a PNG over it becomes a JPEG, a JPEG
	// loses quality (down to 40), then the image is scaled down. Zero
	// means no cap.
	MaxBytes int
	// MaxFullHeight caps a full-page capture, in CSS pixels; a taller page
	// is cut (Image.Truncated). Zero means DefaultMaxFullHeight.
	MaxFullHeight float64
	// MaxPixels caps the pixels captured from the browser, which bounds
	// memory; the capture is scaled down to fit. Zero means
	// DefaultMaxPixels.
	MaxPixels int

	// Sensitive says what to paint over. With the zero value, every
	// password and one-time-code field in the page and its frames is
	// still masked; add Fields for anything else that showed a secret.
	Sensitive Sensitive
	// Unmasked turns masking off entirely. Never set it for an image that
	// an agent or a log will see.
	Unmasked bool
	// MaskPad grows each masked area, in CSS pixels. Zero means
	// DefaultPad; negative means none.
	MaskPad float64
	// Attempts bounds how often the capture is repeated when a sensitive
	// area moved while it was taken. Zero means DefaultAttempts.
	Attempts int

	// Overlay, when set, draws on the captured image (for example
	// set-of-marks labels) before the sensitive areas are painted, so
	// nothing drawn over a sensitive area survives. m maps page
	// coordinates to img's pixels.
	Overlay func(img *image.RGBA, m Mapping)

	// Timeout bounds each browser capture call. Zero means DefaultTimeout.
	Timeout time.Duration
	// Hidden says what to do with a hidden tab.
	Hidden HiddenPolicy
	// Worlds runs the visibility check and, unless Sensitive.Worlds is
	// set, reads cross-site frame sizes.
	Worlds *worlds.Registry
}

// Image is a finished capture. Its pixels never show a masked area.
type Image struct {
	Data   []byte
	Format Format
	Width  int
	Height int
	// Clip is the page area captured, in page coordinates.
	Clip Rect
	// Masked lists the painted areas in the result's pixels (bounding
	// boxes). An element capture that is entirely covered is still
	// returned, with its whole area listed here.
	Masked []image.Rectangle
	// Truncated is set when a full-page capture was cut at MaxFullHeight.
	Truncated bool
	// Tiles is the number of browser captures stitched together.
	Tiles int
	// BeyondViewport is set when the capture used captureBeyondViewport:
	// the page then receives one window "resize" event (its innerWidth and
	// innerHeight do not change). Viewport captures, and element captures
	// inside the viewport, never use it.
	BeyondViewport bool
	// Attempts is how many captures were taken (more than one when a
	// sensitive area moved while the image was taken).
	Attempts int
	// Notes explain choices the caller did not ask for (format changes,
	// scaling, truncation).
	Notes []string
}

// metrics is the geometry of the page at one moment.
type metrics struct {
	viewport Rect    // page coordinates
	content  Rect    // page coordinates
	dpr      float64 // device pixels per CSS pixel
	dprKnown bool    // dpr was reported, not assumed
}

// rawLayoutMetrics adds the deprecated device-pixel viewport to the CSS
// metrics, to estimate the device pixel ratio.
type rawLayoutMetrics struct {
	page.GetLayoutMetricsResult
	VisualViewport *page.VisualViewport `json:"visualViewport,omitempty"`
}

func readMetrics(ctx context.Context, s *cdp.Session) (metrics, error) {
	var lm rawLayoutMetrics
	if err := s.Call(ctx, page.CommandGetLayoutMetrics, nil, &lm); err != nil {
		return metrics{}, err
	}
	m := metrics{dpr: 1}
	if vv := lm.CSSVisualViewport; vv != nil {
		m.viewport = Rect{vv.PageX, vv.PageY, vv.ClientWidth, vv.ClientHeight}
		if d := lm.VisualViewport; d != nil && vv.ClientWidth > 0 && d.ClientWidth > 0 {
			if r := d.ClientWidth / vv.ClientWidth; r >= 0.25 && r <= 8 {
				m.dpr, m.dprKnown = r, true
			}
		}
	} else if lv := lm.CSSLayoutViewport; lv != nil {
		m.viewport = Rect{float64(lv.PageX), float64(lv.PageY), float64(lv.ClientWidth), float64(lv.ClientHeight)}
	}
	if cs := lm.CSSContentSize; cs != nil {
		m.content = Rect{0, 0, cs.Width, cs.Height}
	}
	return m, nil
}

// plan is how one attempt is captured.
type plan struct {
	clip      Rect
	beyond    bool
	scale     float64 // browser-side scale (on top of the pixel ratio)
	tiles     []Rect
	truncated bool // a full page cut at MaxFullHeight
	cut       bool // cut further so the size caps hold
}

func (o *Options) normalize() error {
	if o.Scope == "" {
		o.Scope = ScopeViewport
	}
	switch o.Scope {
	case ScopeViewport, ScopeFull:
	case ScopeElement:
		if o.Element == nil && o.Area == nil {
			return action.New(action.CodeInvalidArgs, "an element screenshot needs an element", "Pass target.")
		}
		if o.Element != nil && o.Element.Session == nil {
			return action.New(action.CodeInvalidArgs, "the element has no session", "Resolve the target again.")
		}
	default:
		return action.New(action.CodeInvalidArgs, fmt.Sprintf("unknown screenshot scope %q", o.Scope), "Use viewport, full or element.")
	}
	if o.Format == "" {
		o.Format = JPEG
		if o.Scope == ScopeElement {
			o.Format = PNG
		}
	}
	switch o.Format {
	case PNG, JPEG, WebP:
	default:
		return action.New(action.CodeInvalidArgs, fmt.Sprintf("unknown image format %q", o.Format), "Use png, jpeg or webp.")
	}
	if o.Quality <= 0 {
		o.Quality = DefaultQuality
	}
	o.Quality = min(o.Quality, 100)
	if o.Padding == 0 {
		o.Padding = DefaultElementPad
	}
	o.Padding = max(o.Padding, 0)
	if o.MaskPad == 0 {
		o.MaskPad = DefaultPad
	}
	o.MaskPad = max(o.MaskPad, 0)
	if o.MaxFullHeight <= 0 {
		o.MaxFullHeight = DefaultMaxFullHeight
	}
	if o.MaxPixels <= 0 {
		o.MaxPixels = DefaultMaxPixels
	}
	if o.Attempts <= 0 {
		o.Attempts = DefaultAttempts
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.MaxDim > 0 {
		if o.MaxWidth == 0 || o.MaxDim < o.MaxWidth {
			o.MaxWidth = o.MaxDim
		}
		if o.MaxHeight == 0 || o.MaxDim < o.MaxHeight {
			o.MaxHeight = o.MaxDim
		}
	}
	if o.Sensitive.Worlds == nil {
		o.Sensitive.Worlds = o.Worlds
	}
	if o.Sensitive.FrameTimeout <= 0 {
		o.Sensitive.FrameTimeout = DefaultFrameTimeout
	}
	return nil
}

// Capture takes a screenshot of the page behind s (a page target's
// session). Unless Unmasked is set, sensitive areas are measured before and
// after the browser captures, and painted over before the image is
// encoded; if they moved in between, or the browser reports that something
// holding one moved or was animated meanwhile, the capture is repeated
// (after the animation ends, when the browser says when), and after
// Attempts tries, or at once for an animation that never ends, it fails
// with SCREENSHOT_MASK_FAILED instead of returning an image that might show
// them. Pages without sensitive areas pay nothing for the motion checks.
//
// Capture never changes the page's viewport or emulation, never scrolls,
// and runs no script in the page (reading animation keyframes and the
// page's clock happens in our isolated world). Full-page captures, and element captures
// outside the viewport, use captureBeyondViewport, which fires one window
// resize event in the page (see Image.BeyondViewport).
func Capture(ctx context.Context, s *cdp.Session, o Options) (*Image, error) {
	if err := o.normalize(); err != nil {
		return nil, err
	}
	if o.Hidden == HiddenRefuse {
		if o.Worlds == nil {
			return nil, action.New(action.CodeInvalidArgs, "checking for a hidden tab needs the isolated-world registry", "Set Worlds.")
		}
		if hidden, err := isHidden(ctx, s, o.Worlds); err == nil && hidden {
			return nil, tabHidden(nil)
		}
	}
	var (
		before, after *Measurement
		p             plan
		tiles         []tile
		err           error
		w             *watch
	)
	defer func() {
		// An attempt cut short by an error still turns the reports off.
		w.stop(ctx)
		w.close()
	}()
	attempt := 0
	dprSeen := 0.0
	for {
		attempt++
		if !o.Unmasked {
			if before, err = measureWithin(ctx, s, o); err != nil {
				return nil, maskFailed(err, "the sensitive fields of the page could not be located")
			}
			if before.moves() {
				// Watch for motion from before the measurement the
				// capture is judged by (see motion.go).
				if w, err = startWatch(ctx, s, o, before); err != nil {
					return nil, maskFailed(err, "the motion of the sensitive fields could not be followed")
				}
				if before, err = measureWithin(ctx, s, o); err != nil {
					return nil, maskFailed(err, "the sensitive fields of the page could not be located")
				}
			}
		}
		pctx, cancel := context.WithTimeout(ctx, o.Timeout)
		m, err := readMetrics(pctx, s)
		if err == nil && dprSeen > 0 {
			m.dpr, m.dprKnown = dprSeen, true
		}
		if err == nil && !m.dprKnown {
			m.dpr, err = probeDPR(pctx, s, m.viewport)
		}
		if err == nil {
			p, err = planCapture(pctx, s, o, m)
		}
		cancel()
		if err != nil {
			if action.CodeOf(err) == "" {
				err = captureFailed(err)
			}
			return nil, err
		}
		var regs []Region
		if before != nil {
			regs = before.Regions
		}
		moved := ""
		var seen []*Measurement
		if before.transformed() {
			// Script can move a transformed field without any report:
			// measure once more at a random moment before the capture.
			if moved, seen, err = sample(ctx, s, o, before, seen); err != nil {
				return nil, maskFailed(err, "the sensitive fields of the page could not be located")
			}
		}
		passthrough := !needsDecode(o, p, regs)
		if tiles, err = captureTiles(ctx, s, o, p, passthrough, m.dpr); err != nil {
			var rp *replan
			if errors.As(err, &rp) && dprSeen == 0 {
				// The pixel ratio was misjudged: plan again with the one
				// the browser used (once).
				dprSeen = rp.dpr
				attempt--
				w.stop(ctx)
				w.close()
				w = nil
				continue
			}
			return nil, err
		}
		if o.Unmasked {
			break
		}
		if after, err = measureWithin(ctx, s, o); err != nil {
			wipe(tiles)
			return nil, maskFailed(err, "the sensitive fields of the page could not be located")
		}
		if moved == "" && !before.same(after, moveTolerance) {
			moved = "a sensitive field was at another place after the screenshot than before"
		}
		if moved == "" && before.transformed() {
			if moved, seen, err = sample(ctx, s, o, before, seen); err != nil {
				wipe(tiles)
				return nil, maskFailed(err, "the sensitive fields of the page could not be located")
			}
		}
		var mv motion
		if w != nil {
			w.beyond = p.beyond
			mv = w.finish(ctx, append(seen, before, after)...)
			w = nil
			if moved == "" {
				moved = mv.why
			}
		}
		if moved == "" {
			break
		}
		wipe(tiles)
		if mv.endless || attempt >= o.Attempts {
			return nil, maskFailed(nil, fmt.Sprintf("a sensitive field kept moving while the screenshot was taken (%d tries): %s", attempt, moved))
		}
		if mv.wait > 0 {
			t := time.NewTimer(mv.wait)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return nil, maskFailed(ctx.Err(), "the screenshot was cancelled")
			}
		}
	}
	img, err := finish(o, p, before, tiles)
	if err != nil {
		return nil, err
	}
	img.Attempts = attempt
	if o.Format == WebP && img.Format == WebP && o.MaxBytes > 0 && len(img.Data) > o.MaxBytes {
		// The browser's WebP is over the budget and cannot be re-encoded
		// here: take it again as JPEG.
		o.Format = JPEG
		again, err := Capture(ctx, s, o)
		if err != nil {
			return nil, err
		}
		again.Notes = append(again.Notes, "returned as JPEG: the WebP image was over the byte limit")
		return again, nil
	}
	return img, nil
}

// sample measures the sensitive areas again after a random wait and
// reports whether they are not where ref has them.
func sample(ctx context.Context, s *cdp.Session, o Options, ref *Measurement, seen []*Measurement) (string, []*Measurement, error) {
	if err := jitter(ctx); err != nil {
		return "", seen, err
	}
	m, err := measureWithin(ctx, s, o)
	if err != nil {
		return "", seen, err
	}
	seen = append(seen, m)
	if !ref.same(m, moveTolerance) {
		return "a sensitive field was at another place shortly before or after the screenshot", seen, nil
	}
	return "", seen, nil
}

// measureWithin is Measure bounded by the capture timeout: a page whose
// main thread is stuck must not hold the capture forever.
func measureWithin(ctx context.Context, s *cdp.Session, o Options) (*Measurement, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	return Measure(ctx, s, o.Sensitive)
}

// planCapture works out the clip, scale and tiles of one attempt.
func planCapture(ctx context.Context, s *cdp.Session, o Options, m metrics) (plan, error) {
	var p plan
	page := Rect{0, 0, math.Max(m.content.W, m.viewport.X+m.viewport.W), math.Max(m.content.H, m.viewport.Y+m.viewport.H)}
	switch o.Scope {
	case ScopeViewport:
		p.clip = m.viewport
	case ScopeFull:
		p.clip = Rect{0, 0, m.content.W, m.content.H}
		if p.clip.W <= 0 || p.clip.H <= 0 {
			p.clip = m.viewport
		}
		if p.clip.H > o.MaxFullHeight {
			p.clip.H = o.MaxFullHeight
			p.truncated = true
		}
	case ScopeElement:
		var box Rect
		if o.Element != nil {
			b, err := elementBox(ctx, s, *o.Element, o.Sensitive)
			if err != nil {
				return p, err
			}
			box = Rect{b.X + m.viewport.X, b.Y + m.viewport.Y, b.W, b.H}
		} else {
			box = *o.Area
		}
		box = Rect{box.X - o.Padding, box.Y - o.Padding, box.W + 2*o.Padding, box.H + 2*o.Padding}
		p.clip = box.Intersect(page)
		if p.clip.Empty() {
			return p, action.Wrap(ErrNotRendered, action.CodeNotVisible, "the element has no visible box to capture",
				"Scroll it into view or take a snapshot to check it is shown.")
		}
		p.clip = snapRect(p.clip)
	}
	if p.clip.Empty() {
		return p, captureFailed(errors.New("the page has no size"))
	}
	in := m.viewport
	p.beyond = p.clip.X < in.X-moveTolerance || p.clip.Y < in.Y-moveTolerance ||
		p.clip.X+p.clip.W > in.X+in.W+moveTolerance || p.clip.Y+p.clip.H > in.Y+in.H+moveTolerance

	// Browser-side scale: as large as the caps allow, never above 1.
	scale := fitScale(o, p.clip, m.dpr)
	if scale < minScale {
		// Even at the smallest scale the whole area breaks the caps:
		// capture only its top-left part, the most that fits at that
		// scale.
		k := m.dpr * minScale
		if o.MaxWidth > 0 {
			p.clip.W = math.Min(p.clip.W, float64(o.MaxWidth)/k)
		}
		if o.MaxHeight > 0 {
			p.clip.H = math.Min(p.clip.H, float64(o.MaxHeight)/k)
		}
		if px := p.clip.W * p.clip.H * k * k; px > float64(o.MaxPixels) {
			p.clip.H = math.Max(1, float64(o.MaxPixels)/(p.clip.W*k*k))
			if px := p.clip.W * p.clip.H * k * k; px > float64(o.MaxPixels) {
				p.clip.W = math.Max(1, float64(o.MaxPixels)/(p.clip.H*k*k))
			}
		}
		p.clip.W, p.clip.H = math.Floor(p.clip.W), math.Floor(p.clip.H)
		p.cut = true
		scale = math.Max(fitScale(o, p.clip, m.dpr), minScale)
	}
	p.scale = scale

	// Strips no taller than tileDevicePixels.
	tileCSS := math.Floor(tileDevicePixels / (m.dpr * p.scale))
	if tileCSS < 1 {
		tileCSS = 1
	}
	for y := p.clip.Y; y < p.clip.Y+p.clip.H; y += tileCSS {
		h := math.Min(tileCSS, p.clip.Y+p.clip.H-y)
		p.tiles = append(p.tiles, Rect{p.clip.X, y, p.clip.W, h})
	}
	return p, nil
}

// fitScale is the largest browser-side scale (at most 1) at which clip,
// at pixel ratio dpr, fits the size and pixel caps of o, with a margin so
// the browser's rounding cannot push it over.
func fitScale(o Options, clip Rect, dpr float64) float64 {
	dw, dh := clip.W*dpr, clip.H*dpr
	scale := 1.0
	if o.MaxWidth > 0 {
		scale = math.Min(scale, float64(o.MaxWidth)/dw)
	}
	if o.MaxHeight > 0 {
		scale = math.Min(scale, float64(o.MaxHeight)/dh)
	}
	if px := dw * dh * scale * scale; px > float64(o.MaxPixels) {
		scale *= math.Sqrt(float64(o.MaxPixels) / px)
	}
	if scale < 1 {
		scale *= 0.999
	}
	return scale
}

// snapRect rounds r outwards to whole CSS pixels.
func snapRect(r Rect) Rect {
	x0, y0 := math.Floor(r.X), math.Floor(r.Y)
	x1, y1 := math.Ceil(r.X+r.W), math.Ceil(r.Y+r.H)
	return Rect{x0, y0, x1 - x0, y1 - y0}
}

// elementBox returns the bounding box of the element's quads in top-level
// viewport coordinates.
func elementBox(ctx context.Context, top *cdp.Session, f Field, sens Sensitive) (Rect, error) {
	chain, err := chainTo(ctx, top, f.Session, sens)
	if err != nil {
		return Rect{}, err
	}
	quads, err := contentQuads(ctx, f.Session, f.Node)
	if err != nil {
		return Rect{}, captureFailed(err)
	}
	var all Polygon
	for _, q := range quads {
		all = append(all, mapChain(q, chain)...)
	}
	if len(all) == 0 {
		return Rect{}, action.Wrap(ErrNotRendered, action.CodeNotVisible, "the element is not rendered (hidden, detached or outside its frame)",
			"Take a snapshot to check it is shown.")
	}
	return all.Bounds(), nil
}

// chainTo returns the frame maps from session s out to top, innermost
// first.
func chainTo(ctx context.Context, top, s *cdp.Session, sens Sensitive) ([]frameMap, error) {
	var chain []frameMap
	for s.ID() != top.ID() {
		parent := s.Parent()
		if parent == nil || parent.ID() == "" {
			return nil, action.New(action.CodeInvalidArgs, "the element is not in this tab", "Resolve the target again.")
		}
		if sens.FrameTimeout <= 0 {
			sens.FrameTimeout = DefaultFrameTimeout
		}
		m, _, rendered, err := ownerMap(ctx, parent, s, sens)
		if err != nil {
			return nil, captureFailed(err)
		}
		if !rendered {
			return nil, action.Wrap(ErrNotRendered, action.CodeNotVisible, "the element's frame is not rendered", "Take a snapshot to check it is shown.")
		}
		chain = append(chain, m)
		s = parent
	}
	return chain, nil
}

// needsDecode reports whether the browser's image must be decoded and
// re-encoded: something must be painted on it, strips stitched, or the
// format is one the browser cannot be asked for as is.
func needsDecode(o Options, p plan, regs []Region) bool {
	if len(p.tiles) > 1 || o.Overlay != nil {
		return true
	}
	for _, r := range regs {
		if !r.Poly.finite() {
			return true
		}
		b := r.Poly.Bounds()
		g := Rect{b.X - o.MaskPad - 1, b.Y - o.MaskPad - 1, b.W + 2*o.MaskPad + 2, b.H + 2*o.MaskPad + 2}
		if !g.Intersect(p.clip).Empty() {
			return true
		}
	}
	return false
}

// tile is one browser capture and the page area it shows.
type tile struct {
	clip Rect
	data []byte
	fmt  Format
}

func wipe(ts []tile) {
	for _, t := range ts {
		clear(t.data)
	}
}

// captureTiles asks the browser for each strip of the plan.
func captureTiles(ctx context.Context, s *cdp.Session, o Options, p plan, passthrough bool, dpr float64) ([]tile, error) {
	f, q := o.Format, o.Quality
	if !passthrough {
		// An intermediate image: lossless when the result is PNG, a
		// high-quality JPEG otherwise (faster to move and decode).
		if o.Format == PNG {
			f = PNG
		} else {
			f, q = JPEG, max(q, 92)
		}
	}
	out := make([]tile, 0, len(p.tiles))
	for _, c := range p.tiles {
		yes := true
		params := page.CaptureScreenshotParams{
			Format:                page.CaptureScreenshotFormat(f),
			Clip:                  &page.Viewport{X: c.X, Y: c.Y, Width: c.W, Height: c.H, Scale: p.scale},
			FromSurface:           &yes,
			CaptureBeyondViewport: &p.beyond,
		}
		if f != PNG {
			qq := int64(q)
			params.Quality = &qq
		}
		if !passthrough {
			params.OptimizeForSpeed = &yes
		}
		cctx, cancel := context.WithTimeout(ctx, o.Timeout)
		res, err := cdproto.Call(cctx, s, page.CaptureScreenshot, params)
		cancel()
		if err != nil {
			wipe(out)
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				if o.Worlds != nil {
					hctx, hcancel := context.WithTimeout(ctx, 2*time.Second)
					hidden, herr := isHidden(hctx, s, o.Worlds)
					hcancel()
					if herr == nil && hidden {
						return nil, tabHidden(err)
					}
				}
				return nil, action.Wrap(errors.Join(ErrTimeout, err), CodeTimeout, "the browser did not deliver the screenshot in time",
					"Make sure the tab is shown (not minimized or in the background), then retry; or use scope viewport.")
			}
			return nil, captureFailed(err)
		}
		if len(res.Data) == 0 {
			wipe(out)
			return nil, captureFailed(errors.New("the browser returned an empty image"))
		}
		if len(out) == 0 {
			// The first strip shows the pixel ratio the browser really
			// used; a larger one than planned would break the caps.
			if w, _, ok := imageSize(res.Data, f); ok && c.W*p.scale > 0 {
				if actual := float64(w) / (c.W * p.scale); actual > dpr*1.05+0.5/(c.W*p.scale) {
					clear(res.Data)
					return nil, &replan{dpr: actual}
				}
			}
		}
		out = append(out, tile{clip: c, data: res.Data, fmt: f})
	}
	return out, nil
}

// replan reports that the browser renders at a higher pixel ratio than
// the plan assumed.
type replan struct{ dpr float64 }

func (r *replan) Error() string { return fmt.Sprintf("shot: device pixel ratio is %.3f", r.dpr) }

// probeDPR measures the device pixel ratio with a one-pixel capture inside
// the viewport (no effect the page can observe).
func probeDPR(ctx context.Context, s *cdp.Session, vp Rect) (float64, error) {
	no, yes := false, true
	res, err := cdproto.Call(ctx, s, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format: page.CaptureScreenshotFormatPng, FromSurface: &yes, CaptureBeyondViewport: &no,
		Clip: &page.Viewport{X: vp.X, Y: vp.Y, Width: 4, Height: 4, Scale: 1},
	})
	if err != nil {
		return 0, err
	}
	w, _, ok := imageSize(res.Data, PNG)
	if !ok || w <= 0 {
		return 1, nil
	}
	return float64(w) / 4, nil
}

// finish masks, stitches, scales and encodes the tiles.
func finish(o Options, p plan, meas *Measurement, tiles []tile) (*Image, error) {
	img := &Image{Clip: p.clip, Truncated: p.truncated, Tiles: len(tiles), BeyondViewport: p.beyond}
	if p.truncated {
		img.Notes = append(img.Notes, fmt.Sprintf("the page is taller than %.0f CSS pixels; only its top part was captured", o.MaxFullHeight))
	}
	if p.cut {
		img.Truncated = true
		img.Notes = append(img.Notes, fmt.Sprintf("the area is too large for the size limits; only its top-left %.0fx%.0f CSS pixels were captured", p.clip.W, p.clip.H))
	}
	var regs []Region
	if meas != nil {
		regs = meas.Regions
	}
	if !needsDecode(o, p, regs) {
		t := tiles[0]
		w, h, ok := imageSize(t.data, t.fmt)
		// WebP cannot be decoded here: it is passed on as the browser made
		// it (Capture retakes it as JPEG when it is over MaxBytes).
		if t.fmt == WebP || ok && fits(o, w, h) && (o.MaxBytes == 0 || len(t.data) <= o.MaxBytes) {
			img.Data, img.Format, img.Width, img.Height = t.data, t.fmt, w, h
			return img, nil
		}
	}
	defer wipe(tiles)
	polys := make([]Polygon, len(regs))
	for i, r := range regs {
		polys[i] = r.Poly
	}
	// Decode and stitch the strips, draw the caller's overlay, then mask
	// each strip with its own mapping (strip heights are rounded
	// separately, so one mapping for the whole image could drift).
	var parts []*image.RGBA
	width, height := 0, 0
	for _, t := range tiles {
		src, err := decodeLimited(t.data, t.fmt, decodeLimit(o.MaxPixels))
		if err != nil {
			for _, part := range parts {
				clear(part.Pix)
			}
			return nil, captureFailed(err)
		}
		rgba := toRGBA(src)
		parts = append(parts, rgba)
		width = max(width, rgba.Bounds().Dx())
		height += rgba.Bounds().Dy()
	}
	full := parts[0]
	strips := []image.Rectangle{full.Bounds()}
	if len(parts) > 1 {
		full = image.NewRGBA(image.Rect(0, 0, width, height))
		strips = strips[:0]
		y := 0
		for _, part := range parts {
			r := image.Rect(0, y, part.Bounds().Dx(), y+part.Bounds().Dy())
			draw.Draw(full, r, part, part.Bounds().Min, draw.Src)
			strips = append(strips, r)
			y += part.Bounds().Dy()
			clear(part.Pix)
		}
	}
	if o.Overlay != nil {
		o.Overlay(full, MappingFor(p.clip, full.Bounds()))
	}
	for i, t := range tiles {
		sub := full.SubImage(strips[i]).(*image.RGBA)
		MaskImage(sub, polys, MappingFor(t.clip, sub.Bounds()), o.MaskPad)
	}
	// Masked areas in the stitched image's pixels.
	whole := MappingFor(p.clip, full.Bounds())
	for _, poly := range polys {
		if r := pixelBox(poly, whole, o.MaskPad, full.Bounds()); !r.Empty() && !slices.Contains(img.Masked, r) {
			img.Masked = append(img.Masked, r)
		}
	}
	out := full
	if w, h := fitSize(o, full.Bounds().Dx(), full.Bounds().Dy()); w != full.Bounds().Dx() || h != full.Bounds().Dy() {
		out = resize(full, w, h)
		img.Notes = append(img.Notes, fmt.Sprintf("scaled to %dx%d to fit the size limit", w, h))
	}
	format := o.Format
	if format == WebP {
		format = JPEG
		img.Notes = append(img.Notes, "returned as JPEG: masked or stitched images are encoded here, and only the browser encodes WebP")
	}
	data, format, out, notes, err := encodeWithin(out, format, o.Quality, o.MaxBytes)
	if err != nil {
		return nil, err
	}
	img.Notes = append(img.Notes, notes...)
	img.Data, img.Format = data, format
	img.Width, img.Height = out.Bounds().Dx(), out.Bounds().Dy()
	if img.Width != full.Bounds().Dx() || img.Height != full.Bounds().Dy() {
		sx, sy := float64(img.Width)/float64(full.Bounds().Dx()), float64(img.Height)/float64(full.Bounds().Dy())
		for i, r := range img.Masked {
			img.Masked[i] = image.Rect(int(math.Floor(float64(r.Min.X)*sx)), int(math.Floor(float64(r.Min.Y)*sy)),
				int(math.Ceil(float64(r.Max.X)*sx)), int(math.Ceil(float64(r.Max.Y)*sy)))
		}
	}
	return img, nil
}

// pixelBox is the bounding box, in image pixels, of the painted area of
// poly.
func pixelBox(poly Polygon, m Mapping, pad float64, bounds image.Rectangle) image.Rectangle {
	if !poly.finite() {
		return bounds
	}
	b := poly.Bounds()
	b = Rect{b.X - pad, b.Y - pad, b.W + 2*pad, b.H + 2*pad}
	p0, p1 := m.ToImage(Point{b.X, b.Y}), m.ToImage(Point{b.X + b.W, b.Y + b.H})
	r := image.Rect(toInt(math.Floor(p0.X))-1, toInt(math.Floor(p0.Y))-1, toInt(math.Ceil(p1.X))+1, toInt(math.Ceil(p1.Y))+1)
	return r.Intersect(bounds)
}

// decodeLimit is the most pixels one browser image may declare: the
// capture's pixel cap with room for rounding, never above maxDecodePixels.
// planCapture keeps every strip within MaxPixels, given the right pixel
// ratio (readMetrics).
func decodeLimit(maxPixels int) int {
	return min(maxPixels+maxPixels/8, maxDecodePixels)
}

// decode decodes b after checking the size its header declares against
// the default pixel cap, so a corrupt or hostile header cannot make the
// decoder allocate a huge canvas.
func decode(b []byte, f Format) (image.Image, error) {
	return decodeLimited(b, f, decodeLimit(DefaultMaxPixels))
}

func decodeLimited(b []byte, f Format, limit int) (image.Image, error) {
	w, h, ok := imageSize(b, f)
	if !ok {
		return nil, fmt.Errorf("shot: unreadable %s header", f)
	}
	if w <= 0 || h <= 0 || int64(w)*int64(h) > int64(limit) {
		return nil, fmt.Errorf("shot: the %s image declares %dx%d pixels, over the limit of %d", f, w, h, limit)
	}
	return decodeRaw(b, f)
}

func decodeRaw(b []byte, f Format) (image.Image, error) {
	switch f {
	case PNG:
		return png.Decode(bytes.NewReader(b))
	case JPEG:
		return jpeg.Decode(bytes.NewReader(b))
	}
	return nil, fmt.Errorf("shot: cannot decode %s", f)
}

func toRGBA(src image.Image) *image.RGBA {
	if r, ok := src.(*image.RGBA); ok && r.Bounds().Min == (image.Point{}) {
		return r
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	if n, ok := src.(*image.NRGBA); ok {
		clear(n.Pix)
	}
	return dst
}

func isHidden(ctx context.Context, s *cdp.Session, w *worlds.Registry) (bool, error) {
	var hidden bool
	err := w.CallValue(ctx, s, "", `function(){return document.visibilityState==='hidden'}`, nil, &hidden)
	return hidden, err
}

func tabHidden(cause error) *action.Error {
	return action.Wrap(errors.Join(ErrTabHidden, cause), action.CodeTabHidden,
		"the tab is in the background of its window, so the browser draws nothing for it",
		"Switch to the tab first (tabs switch), then take the screenshot.")
}

func captureFailed(cause error) *action.Error {
	return action.Wrap(errors.Join(ErrCapture, cause), CodeFailed, "the screenshot could not be taken",
		"Use scope viewport, or a smaller area.")
}
