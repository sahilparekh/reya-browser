package shot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"runtime"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/domsnapshot"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// The fixture paints every sensitive element solid magenta (background and
// text) on a green page, so a masked capture must contain no magenta pixel
// at all; a blue block that is not sensitive must stay blue.
const maskPage = `<!doctype html><html><head><meta charset="utf-8"><style>
html,body{margin:0;background:#00ff00;font:16px sans-serif;color:#000}
.s{background:#ff00ff;color:#ff00ff;border:0;outline:0;caret-color:#ff00ff;font:20px monospace;padding:0}
#pw{position:absolute;left:40px;top:40px;width:220px;height:36px}
#otp{position:absolute;left:10px;top:10px}
#otp input{width:28px;height:36px;margin-right:6px}
#flag{position:absolute;left:320px;top:40px;width:220px;height:36px}
#frame{position:absolute;left:600px;top:20px;width:320px;height:160px;border:4px solid #008800}
#rot{position:absolute;left:120px;top:260px;width:240px;height:40px;transform:rotate(33deg)}
#blue{position:absolute;left:700px;top:300px;width:120px;height:80px;background:#0000ff}
#far{position:absolute;left:300px;top:1700px;width:200px;height:36px}
#fixed{position:fixed;right:30px;bottom:30px;width:160px;height:30px}
#tall{height:2400px}
#box{position:absolute;left:30px;top:110px;width:260px;height:60px}
#same{position:absolute;left:600px;top:420px;width:300px;height:120px;border:0}
#host{position:absolute;left:40px;top:420px}
#shown{position:absolute;left:320px;top:480px;width:220px;height:36px}
</style></head><body>
<div id="tall"></div>
<input id="pw" class="s" type="password" value="S3cretPass!">
<div id="box"><div id="otp"></div></div>
<input id="flag" class="s" type="text" value="flagged-secret-value">
<iframe id="frame" src="https://evil.test/shot-child"></iframe>
<input id="rot" class="s" type="password" value="rotated-secret">
<div id="blue"></div>
<input id="far" class="s" type="password" value="far-secret">
<input id="fixed" class="s" type="password" value="fixed-secret">
<iframe id="same" src="/shot-child"></iframe>
<div id="host"></div>
<input id="shown" class="s" type="text" autocomplete="current-password" value="shown-secret">
<script>
document.getElementById('host').attachShadow({mode:'closed'}).innerHTML =
  '<input type="password" value="shadow-secret" style="width:200px;height:36px;background:#ff00ff;color:#ff00ff;border:0;outline:0;font:20px monospace">';
const otp=document.getElementById('otp');
for (const d of '493017') { const i=document.createElement('input'); i.className='s'; i.maxLength=1; i.inputMode='numeric'; i.value=d; otp.appendChild(i); }
</script>
</body></html>`

const maskChild = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00}
.s{background:#ff00ff;color:#ff00ff;border:0;outline:0;font:20px monospace}
#cpw{position:absolute;left:30px;top:50px;width:200px;height:34px}
</style></head><body><input id="cpw" class="s" type="password" value="frame-secret"></body></html>`

// A password field that never stops moving.
const movingPage = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00}
@keyframes slide{from{left:0}to{left:600px}}
#m{position:absolute;top:50px;left:0;width:150px;height:30px;background:#ff00ff;color:#ff00ff;border:0;animation:slide 0.7s linear infinite alternate}
</style></head><body><input id="m" type="password" value="moving-secret"></body></html>`

// Cross-site frames two deep, the outer one rotated and scaled.
const nestedPage = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00}
#outer{position:absolute;left:200px;top:150px;width:500px;height:320px;border:6px solid #008800;transform:rotate(12deg) scale(0.8)}
</style></head><body><iframe id="outer" src="https://evil.test/nest-mid"></iframe></body></html>`

const nestedMid = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00}
#inner{position:absolute;left:60px;top:40px;width:360px;height:200px;border:0;transform:rotate(-20deg)}
</style></head><body><iframe id="inner" src="https://idp.test/shot-child"></iframe></body></html>`

func maskPages() map[string]string {
	return map[string]string{
		"app.test/nested":      nestedPage,
		"evil.test/nest-mid":   nestedMid,
		"idp.test/shot-child":  maskChild,
		"app.test/shot":        maskPage,
		"evil.test/shot-child": maskChild,
		"app.test/shot-child":  maskChild,
		"app.test/moving":      movingPage,
	}
}

func isMagenta(r, g, b uint32) bool { return r > 170 && g < 100 && b > 170 }
func isBlue(r, g, b uint32) bool    { return r < 80 && g < 80 && b > 170 }
func isMask(r, g, b uint32) bool {
	return r >= 0x10 && r <= 0x30 && g >= 0x10 && g <= 0x30 && b >= 0x10 && b <= 0x30
}

func decodeAny(t *testing.T, img *Image) image.Image {
	t.Helper()
	var (
		im  image.Image
		err error
	)
	switch img.Format {
	case PNG:
		im, err = png.Decode(bytes.NewReader(img.Data))
	case JPEG:
		im, err = jpeg.Decode(bytes.NewReader(img.Data))
	default:
		t.Fatalf("unexpected format %s", img.Format)
	}
	if err != nil {
		t.Fatal(err)
	}
	if im.Bounds().Dx() != img.Width || im.Bounds().Dy() != img.Height {
		t.Fatalf("reported %dx%d, image is %v", img.Width, img.Height, im.Bounds().Size())
	}
	return im
}

func count(im image.Image, match func(r, g, b uint32) bool) int {
	n := 0
	b := im.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := im.At(x, y).RGBA()
			if match(r>>8, g>>8, bl>>8) {
				n++
			}
		}
	}
	return n
}

// assertMasked checks no sensitive pixel is left, and that the image is
// not simply blank.
func assertMasked(t *testing.T, name string, img *Image, wantBlue bool) {
	t.Helper()
	im := decodeAny(t, img)
	if n := count(im, isMagenta); n > 0 {
		t.Errorf("%s: %d sensitive pixels left unmasked", name, n)
	}
	if n := count(im, isMask); n == 0 {
		t.Errorf("%s: nothing was masked", name)
	}
	if wantBlue && count(im, isBlue) == 0 {
		t.Errorf("%s: the non-sensitive blue block is missing", name)
	}
	for _, secret := range []string{"S3cretPass", "flagged-secret", "frame-secret", "rotated-secret", "493017", "shadow-secret", "shown-secret"} {
		if bytes.Contains(img.Data, []byte(secret)) {
			t.Errorf("%s: the image bytes contain %q", name, secret)
		}
	}
}

// nodeOf returns the backend node id of the element sel in session s.
func (e *env) nodeOf(t *testing.T, s *cdp.Session, sel string) cdproto.BackendNodeID {
	t.Helper()
	ctx := tctx(t)
	o, err := e.w.Call(ctx, s, "", fmt.Sprintf(`function(){return document.querySelector(%q)}`, sel), nil, worldsOpts())
	if err != nil || o == nil || o.ObjectID == "" {
		t.Fatalf("query %s: %v", sel, err)
	}
	d, err := cdproto.Call(ctx, s, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: o.ObjectID})
	if err != nil {
		t.Fatal(err)
	}
	return d.Node.BackendNodeID
}

func TestCaptureMasksSensitiveFields(t *testing.T) {
	e := newEnv(t, maskPages())
	s := e.open(t, "https://app.test/shot", 1, targets.OpenOptions{})
	kids := children(s)
	if len(kids) != 1 {
		t.Fatalf("%d cross-site frames, want 1", len(kids))
	}
	flag := Field{Session: s, Node: e.nodeOf(t, s, "#flag")}
	sens := Sensitive{Fields: []Field{flag}}

	// Without masking the fixture really shows the sensitive colours, so
	// the checks below are meaningful.
	raw, err := Capture(tctx(t), s, Options{Format: PNG, Unmasked: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(decodeAny(t, raw), isMagenta); n < 5000 {
		t.Fatalf("unmasked capture shows only %d sensitive pixels", n)
	}

	m, err := Measure(tctx(t), s, sens)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, r := range m.Regions {
		kinds[r.Kind]++
	}
	// pw, rot, far, fixed, shown, the closed shadow root's field and the
	// two frames' fields; six code boxes; the flag.
	if kinds[KindPassword] != 8 || kinds[KindOTP] != 6 || kinds[KindFlagged] != 1 {
		t.Errorf("regions by kind = %v", kinds)
	}

	t.Run("viewport png", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: sens, Worlds: e.w})
		if err != nil {
			t.Fatal(err)
		}
		if img.BeyondViewport {
			t.Error("a viewport capture used captureBeyondViewport")
		}
		assertMasked(t, "viewport", img, true)
	})
	t.Run("viewport jpeg scaled", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Format: JPEG, Quality: 70, MaxDim: 640, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if img.Width > 640 || img.Height > 640 {
			t.Errorf("size %dx%d over the cap", img.Width, img.Height)
		}
		assertMasked(t, "viewport jpeg", img, true)
	})
	t.Run("full page", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if !img.BeyondViewport || img.Clip.H < 2400 {
			t.Errorf("full page: beyond %v clip %+v", img.BeyondViewport, img.Clip)
		}
		assertMasked(t, "full", img, true)
	})
	t.Run("full page truncated", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: sens, MaxFullHeight: 2000})
		if err != nil {
			t.Fatal(err)
		}
		if !img.Truncated || img.Clip.H != 2000 || img.Height != 2000 {
			t.Errorf("truncated %v clip %+v height %d", img.Truncated, img.Clip, img.Height)
		}
		assertMasked(t, "full truncated", img, true)
	})
	t.Run("full page in strips", func(t *testing.T) {
		old := tileDevicePixels
		tileDevicePixels = 333 // strips cut through the masked fields
		defer func() { tileDevicePixels = old }()
		img, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if img.Tiles < 7 || img.Height != int(img.Clip.H) {
			t.Errorf("%d strips, height %d for clip %+v", img.Tiles, img.Height, img.Clip)
		}
		assertMasked(t, "full strips", img, true)
	})
	t.Run("unmeasurable frame is masked whole", func(t *testing.T) {
		// Every cross-site frame's budget has run out before it is asked
		// anything. (A FrameTimeout of 1ns is not enough on Windows, where
		// the deadline can still be ahead while the frame answers: then
		// the frame is measured, and its motion watch, which gets the same
		// budget, fails.)
		old := frameBudget
		frameBudget = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx, cancel
		}
		defer func() { frameBudget = old }()
		s2 := sens
		m, err := Measure(tctx(t), s, s2)
		if err != nil {
			t.Fatal(err)
		}
		var frame *Region
		for i, r := range m.Regions {
			if r.Kind == KindFrame {
				frame = &m.Regions[i]
			}
		}
		if frame == nil {
			t.Fatal("no whole-frame region")
		}
		if b := frame.Poly.Bounds(); b.W < 300 || b.H < 150 {
			t.Errorf("frame region %+v does not cover the frame", b)
		}
		img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: s2})
		if err != nil {
			t.Fatal(err)
		}
		assertMasked(t, "frame fallback", img, true)
	})
	t.Run("field of another tab", func(t *testing.T) {
		other := e.open(t, "https://app.test/shot", 1, targets.OpenOptions{Background: true})
		bad := Sensitive{Fields: []Field{{Session: other, Node: e.nodeOf(t, other, "#flag")}}}
		_, err := Capture(tctx(t), s, Options{Sensitive: bad})
		if !errors.Is(err, ErrMaskFailed) {
			t.Fatalf("err = %v, want a mask failure", err)
		}
	})
	t.Run("element password", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#pw")}, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if len(img.Masked) == 0 {
			t.Error("element capture of a password field lists no masked area")
		}
		im := decodeAny(t, img)
		if n := count(im, isMagenta); n > 0 {
			t.Errorf("%d sensitive pixels left", n)
		}
	})
	t.Run("element otp group", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#box")}, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		assertMasked(t, "otp", img, false)
	})
	t.Run("element in cross-site frame", func(t *testing.T) {
		child := kids[0]
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: child, Node: e.nodeOf(t, child, "#cpw")}, Padding: 12, Sensitive: sens, Worlds: e.w})
		if err != nil {
			t.Fatal(err)
		}
		if img.Clip.W < 200 || img.Clip.W > 240 {
			t.Errorf("clip %+v does not match the frame's field", img.Clip)
		}
		assertMasked(t, "frame element", img, false)
	})
	t.Run("element frame owner", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#frame")}, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		assertMasked(t, "frame", img, false)
	})
	t.Run("element rotated", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#rot")}, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		// The rotated field's bounding box is much taller than the field.
		if img.Clip.H < 100 {
			t.Errorf("clip %+v is not the rotated field's bounds", img.Clip)
		}
		assertMasked(t, "rotated", img, false)
		im := decodeAny(t, img)
		// The corners of the bounding box are outside the rotated field:
		// the mask follows the polygon, not the box.
		if n := count(im, func(r, g, b uint32) bool { return g > 200 && r < 80 && b < 80 }); n == 0 {
			t.Error("the mask covered the whole bounding box of a rotated field")
		}
	})
	t.Run("element below the fold", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#far")}, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if !img.BeyondViewport {
			t.Error("an element below the fold was captured without captureBeyondViewport")
		}
		assertMasked(t, "far", img, false)
	})
	t.Run("scrolled viewport", func(t *testing.T) {
		var y float64
		e.eval(t, s, `function(){scrollTo(0,1500);return scrollY}`, &y)
		defer e.eval(t, s, `function(){scrollTo(0,0);return scrollY}`, &y)
		img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if img.Clip.Y != 1500 {
			t.Errorf("clip %+v, want the scrolled viewport", img.Clip)
		}
		im := decodeAny(t, img)
		if n := count(im, isMagenta); n > 0 {
			t.Errorf("%d sensitive pixels left", n)
		}
		if n := count(im, isMask); n < 2000 {
			t.Errorf("only %d masked pixels: the far and fixed fields should be covered", n)
		}
		full, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		assertMasked(t, "scrolled full", full, true)
	})
	t.Run("webp only untouched", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Format: WebP, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if img.Format != JPEG || len(img.Notes) == 0 {
			t.Errorf("a masked webp request returned %s (notes %v)", img.Format, img.Notes)
		}
		assertMasked(t, "webp", img, true)
		area := Rect{700, 300, 120, 80} // the blue block only
		clean, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Area: &area, Format: WebP, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if clean.Format != WebP || clean.Width == 0 || !bytes.HasPrefix(clean.Data, []byte("RIFF")) {
			t.Errorf("an area without sensitive fields came back as %s %dx%d", clean.Format, clean.Width, clean.Height)
		}
	})
	t.Run("overlay is masked too", func(t *testing.T) {
		var got Mapping
		img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: sens, Overlay: func(im *image.RGBA, m Mapping) {
			got = m
			// A magenta label over the password field and one over the
			// blue block.
			for _, r := range []Rect{{50, 45, 60, 20}, {710, 310, 30, 20}} {
				p0, p1 := m.ToImage(Point{r.X, r.Y}), m.ToImage(Point{r.X + r.W, r.Y + r.H})
				draw.Draw(im, image.Rect(int(p0.X), int(p0.Y), int(p1.X), int(p1.Y)), image.NewUniform(color.RGBA{255, 0, 255, 255}), image.Point{}, draw.Src)
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		if got.ScaleX != 1 || got.Clip.W != img.Clip.W {
			t.Errorf("overlay mapping %+v", got)
		}
		im := decodeAny(t, img)
		if n := count(im, isMagenta); n != 600 {
			t.Errorf("%d magenta pixels, want exactly the 600 of the label outside sensitive areas", n)
		}
	})
	t.Run("byte limit", func(t *testing.T) {
		img, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, MaxBytes: 20000, Sensitive: sens})
		if err != nil {
			t.Fatal(err)
		}
		if len(img.Data) > 20000 {
			t.Errorf("%d bytes over the limit", len(img.Data))
		}
		assertMasked(t, "small", img, true)
	})
}

func TestCaptureFailsClosedOnMovingField(t *testing.T) {
	e := newEnv(t, maskPages())
	s := e.open(t, "https://app.test/moving", 0, targets.OpenOptions{})
	img, err := Capture(tctx(t), s, Options{Format: PNG})
	if err == nil {
		// The field may happen to be measured at the same place twice; the
		// image must then still be fully masked.
		if n := count(decodeAny(t, img), isMagenta); n > 0 {
			t.Fatalf("%d sensitive pixels of a moving field left", n)
		}
		t.Logf("the moving field was caught still (%d attempts)", img.Attempts)
		return
	}
	if !errors.Is(err, ErrMaskFailed) || action.CodeOf(err) != CodeMaskFailed {
		t.Fatalf("err = %v, want %s", err, CodeMaskFailed)
	}
	if !strings.Contains(err.Error(), "moving") {
		t.Errorf("message %q does not say the field moved", err)
	}
}

func TestCaptureHiddenTab(t *testing.T) {
	e := newEnv(t, maskPages())
	first := e.open(t, "https://app.test/shot", 1, targets.OpenOptions{})
	_ = e.open(t, "about:blank", 0, targets.OpenOptions{})
	var vis string
	e.eval(t, first, `function(){return document.visibilityState}`, &vis)
	if vis != "hidden" {
		t.Skipf("the first tab is %s after opening another; nothing to test", vis)
	}
	_, err := Capture(tctx(t), first, Options{Hidden: HiddenRefuse, Worlds: e.w})
	if !errors.Is(err, ErrTabHidden) || action.CodeOf(err) != action.CodeTabHidden {
		t.Fatalf("HiddenRefuse: err = %v", err)
	}
	// A headless browser still renders a hidden tab on Linux and macOS. On Windows, headless
	// Chrome backs each window with a real but hidden native window, and whether a background
	// tab there gets frames is not reliable; the flags that would force it are page-visible
	// (see the never-add list in package browser), so the browser is left as it is and
	// HiddenTry must then fail closed with TAB_HIDDEN, not hang or return a blank image.
	sens := Sensitive{Fields: []Field{{Session: first, Node: e.nodeOf(t, first, "#flag")}}}
	img, err := Capture(tctx(t), first, Options{Format: PNG, Worlds: e.w, Sensitive: sens})
	if err != nil && runtime.GOOS == "windows" && errors.Is(err, ErrTabHidden) && action.CodeOf(err) == action.CodeTabHidden {
		t.Logf("HiddenTry on headless Chrome on Windows: %v (accepted there)", err)
		return
	}
	if err != nil {
		t.Fatalf("HiddenTry on a headless browser: %v", err)
	}
	assertMasked(t, "hidden tab", img, true)
}

func TestCaptureObservableEffects(t *testing.T) {
	page := `<!doctype html><html><body style="margin:0;height:3000px;background:#0f0">
<pre id="log"></pre><script>
const L=document.getElementById('log');
addEventListener('resize',()=>L.textContent+='resize ');
addEventListener('scroll',()=>L.textContent+='scroll ');
new MutationObserver(()=>{if(!L.dataset.m)L.dataset.m='1'}).observe(document.documentElement,{subtree:true,attributes:true,childList:true});
</script></body></html>`
	e := newEnv(t, map[string]string{"app.test/fx": page})
	s := e.open(t, "https://app.test/fx", 0, targets.OpenOptions{})
	read := func() string {
		var out string
		e.eval(t, s, `function(){const l=document.getElementById('log');const t=l.textContent;return t}`, &out)
		return out
	}
	if _, err := Capture(tctx(t), s, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "" {
		t.Errorf("a viewport capture was observable: %q", got)
	}
	var mutated string
	e.eval(t, s, `function(){return document.getElementById('log').dataset.m||''}`, &mutated)
	if mutated != "" {
		t.Error("the page saw a DOM mutation during a capture")
	}
	if _, err := Capture(tctx(t), s, Options{Scope: ScopeFull}); err != nil {
		t.Fatal(err)
	}
	// Documented: captureBeyondViewport fires resize events, never scroll.
	got := read()
	if strings.Contains(got, "scroll") {
		t.Errorf("a full-page capture scrolled the page: %q", got)
	}
	t.Logf("page saw during a full-page capture: %q", got)
}

func TestCaptureDevicePixelRatio(t *testing.T) {
	e := newEnvArgs(t, maskPages(), "--force-device-scale-factor=2")
	s := e.open(t, "https://app.test/shot", 1, targets.OpenOptions{})
	var dpr float64
	e.eval(t, s, `function(){return devicePixelRatio}`, &dpr)
	if dpr != 2 {
		t.Skipf("devicePixelRatio is %v", dpr)
	}
	if m, err := readMetrics(tctx(t), s); err != nil || !m.dprKnown || m.dpr != 2 {
		t.Errorf("metrics report ratio %v (known %v, err %v)", m.dpr, m.dprKnown, err)
	}
	if d, err := probeDPR(tctx(t), s, Rect{0, 0, 100, 100}); err != nil || d != 2 {
		t.Errorf("probe ratio %v, %v", d, err)
	}
	flag := Field{Session: s, Node: e.nodeOf(t, s, "#flag")}
	sens := Sensitive{Fields: []Field{flag}}
	img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: sens})
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != int(2*img.Clip.W) {
		t.Errorf("width %d for clip %+v at ratio 2", img.Width, img.Clip)
	}
	assertMasked(t, "dpr2 viewport", img, true)
	full, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: sens, MaxDim: 1568})
	if err != nil {
		t.Fatal(err)
	}
	assertMasked(t, "dpr2 full", full, true)
	el, err := Capture(tctx(t), s, Options{Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#frame")}, Sensitive: sens, Worlds: e.w})
	if err != nil {
		t.Fatal(err)
	}
	assertMasked(t, "dpr2 frame", el, false)
}

func TestCaptureNestedRotatedFrames(t *testing.T) {
	e := newEnv(t, maskPages())
	s := e.open(t, "https://app.test/nested", 1, targets.OpenOptions{})
	mid := children(s)
	if len(mid) != 1 {
		t.Fatalf("%d frames", len(mid))
	}
	// Wait for the inner frame to attach and load.
	deadline := time.Now().Add(slow(20 * time.Second))
	for len(children(mid[0])) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the inner cross-site frame never attached")
		}
		time.Sleep(50 * time.Millisecond)
	}
	inner := children(mid[0])[0]
	for {
		var ready bool
		_ = e.w.CallValue(tctx(t), inner, "", `function(){return document.readyState==='complete'}`, nil, &ready)
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the inner frame did not load")
		}
		time.Sleep(50 * time.Millisecond)
	}
	raw, err := Capture(tctx(t), s, Options{Format: PNG, Unmasked: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(decodeAny(t, raw), isMagenta); n < 2000 {
		t.Fatalf("the inner field shows only %d pixels unmasked", n)
	}
	for _, o := range []Options{
		{Format: PNG, Worlds: e.w},
		{Format: PNG, Scope: ScopeFull},
		{Format: PNG, Scope: ScopeElement, Element: &Field{Session: inner, Node: e.nodeOf(t, inner, "#cpw")}, Worlds: e.w},
	} {
		img, err := Capture(tctx(t), s, o)
		if err != nil {
			t.Fatalf("%s: %v", o.Scope, err)
		}
		assertMasked(t, "nested "+string(o.Scope), img, false)
	}
}

// Pinch zoom (visual viewport scale 2, panned): quads and the clip are both
// relative to the visual viewport, so masks land on the fields. The zoom
// is set by the test only; the package never emulates anything.
func TestCapturePinchZoom(t *testing.T) {
	e := newEnv(t, maskPages())
	s := e.open(t, "https://app.test/shot", 1, targets.OpenOptions{})
	ctx := tctx(t)
	if err := s.Call(ctx, "Emulation.setPageScaleFactor", map[string]any{"pageScaleFactor": 2}, nil); err != nil {
		t.Skipf("cannot pinch-zoom: %v", err)
	}
	if err := s.Call(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": 100, "y": 100, "deltaX": 150, "deltaY": 20}, nil); err != nil {
		t.Fatal(err)
	}
	var off []float64
	e.eval(t, s, `function(){return new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(()=>r([visualViewport.scale, visualViewport.offsetLeft, visualViewport.offsetTop]))))}`, &off)
	if len(off) != 3 || off[0] != 2 || off[1] == 0 {
		t.Fatalf("visual viewport %v: not zoomed and panned", off)
	}
	sens := Sensitive{Fields: []Field{{Session: s, Node: e.nodeOf(t, s, "#flag")}}, Worlds: e.w}
	raw, err := Capture(ctx, s, Options{Format: PNG, Unmasked: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(decodeAny(t, raw), isMagenta); n < 5000 {
		t.Fatalf("the zoomed viewport shows only %d sensitive pixels", n)
	}
	for _, o := range []Options{
		{Format: PNG, Sensitive: sens},
		{Format: PNG, Scope: ScopeFull, Sensitive: sens},
		{Format: PNG, Scope: ScopeElement, Element: &Field{Session: s, Node: e.nodeOf(t, s, "#frame")}, Sensitive: sens},
	} {
		img, err := Capture(ctx, s, o)
		if err != nil {
			t.Fatalf("%s: %v", o.Scope, err)
		}
		assertMasked(t, "zoomed "+string(o.Scope), img, false)
	}
}

// Text a Sensitive.Match picks, drawn magenta: in a scrolled page, through
// generated content, and in a same-site frame. The re-rendering page
// replaces the node showing it every few milliseconds.
const matchPage = `<!doctype html><html><head><meta charset="utf-8"><style>
html,body{margin:0;background:#00ff00;font:24px sans-serif}
.m{color:#ff00ff}#tall{height:2400px}
#a{position:absolute;left:40px;top:640px}
#b{position:absolute;left:40px;top:720px}#b::after{content:attr(data-v);color:#ff00ff}
#f{position:absolute;left:400px;top:600px;width:400px;height:200px;border:0}
#blue{position:absolute;left:40px;top:820px;width:120px;height:60px;background:#0000ff}
</style></head><body><div id="tall"></div>
<p id="a" class="m">MATCH-ME</p><p id="b" data-v="MATCH-ME"></p>
<iframe id="f" src="/match-child"></iframe><div id="blue"></div>
<script>scrollTo(0, 500)</script></body></html>`

const matchChild = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00;font:24px sans-serif}</style></head>
<body><p style="color:#ff00ff;margin:40px">MATCH-ME</p></body></html>`

const matchRerender = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00;font:24px sans-serif}</style></head>
<body><div id="out"></div><script>
setInterval(() => { const p = document.createElement('p'); p.style.color = '#ff00ff'; p.textContent = 'MATCH-ME';
document.getElementById('out').replaceChildren(p); }, 4);</script></body></html>`

// matchText picks the nodes whose value, attributes or rendered text hold
// MATCH-ME.
func matchText(_ *cdp.Session, d *domsnapshot.DocumentSnapshot, strs []string, _ bool) []int {
	has := func(i domsnapshot.StringIndex) bool {
		return i >= 0 && int(i) < len(strs) && strings.Contains(strs[i], "MATCH-ME")
	}
	var out []int
	for i, v := range d.Nodes.NodeValue {
		if has(v) {
			out = append(out, i)
		}
	}
	for i, attrs := range d.Nodes.Attributes {
		for k := 1; k < len(attrs); k += 2 {
			if has(domsnapshot.StringIndex(attrs[k])) {
				out = append(out, i)
			}
		}
	}
	if d.Layout != nil {
		for li, ti := range d.Layout.Text {
			if has(ti) {
				out = append(out, int(d.Layout.NodeIndex[li]))
			}
		}
	}
	return out
}

func TestCaptureMasksMatchedText(t *testing.T) {
	pages := map[string]string{"app.test/match": matchPage, "app.test/match-child": matchChild, "app.test/rerender": matchRerender}
	t.Run("ratio1", func(t *testing.T) { testMatchedText(t, newEnv(t, pages)) })
	t.Run("ratio2", func(t *testing.T) { testMatchedText(t, newEnvArgs(t, pages, "--force-device-scale-factor=2")) })
}

func testMatchedText(t *testing.T, e *env) {
	s := e.open(t, "https://app.test/match", 0, targets.OpenOptions{})
	var y float64
	e.eval(t, s, `function(){return scrollY}`, &y)
	if y != 500 {
		t.Fatalf("scrollY = %v", y)
	}
	raw, err := Capture(tctx(t), s, Options{Format: PNG, Unmasked: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(decodeAny(t, raw), isMagenta); n < 100 {
		t.Fatalf("unmasked capture shows only %d matched pixels", n)
	}
	img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: Sensitive{Match: matchText}})
	if err != nil {
		t.Fatal(err)
	}
	im := decodeAny(t, img)
	if n := count(im, isMagenta); n > 0 {
		t.Errorf("%d matched pixels left", n)
	}
	if count(im, isBlue) == 0 {
		t.Error("the blue block was masked too")
	}
	full, err := Capture(tctx(t), s, Options{Scope: ScopeFull, Format: PNG, Sensitive: Sensitive{Match: matchText}, MaxDim: 1568})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(decodeAny(t, full), isMagenta); n > 0 {
		t.Errorf("full page: %d matched pixels left", n)
	}
	seen := map[image.Rectangle]bool{}
	for _, r := range img.Masked {
		if seen[r] {
			t.Errorf("region %+v masked twice", r)
		}
		seen[r] = true
	}

	// A node replaced every few milliseconds is masked or the capture fails closed.
	e.nav(t, s, "https://app.test/rerender", 0)
	for range 3 {
		img, err := Capture(tctx(t), s, Options{Format: PNG, Sensitive: Sensitive{Match: matchText}})
		if err != nil {
			if !errors.Is(err, ErrMaskFailed) {
				t.Fatalf("re-rendered: %v", err)
			}
			continue
		}
		if n := count(decodeAny(t, img), isMagenta); n > 0 {
			t.Errorf("re-rendered: %d matched pixels left", n)
		}
	}
}
