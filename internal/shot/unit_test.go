package shot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/chromedp/cdproto/domsnapshot"
)

func TestHullAndGrow(t *testing.T) {
	sq := Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}, {5, 5}, {10, 0}}
	h := hull(sq)
	if len(h) != 4 {
		t.Fatalf("hull = %v, want the 4 corners", h)
	}
	g := grow(sq, 2)
	if b := g.Bounds(); b != (Rect{-2, -2, 14, 14}) {
		t.Fatalf("grown bounds = %+v", b)
	}
	// A rotated square grown by d contains every point within d of it.
	rot := Polygon{{0, -5}, {5, 0}, {0, 5}, {-5, 0}}
	g = grow(rot, 1)
	for _, p := range []Point{{0, -5.9}, {5.9, 0}, {3.2, 3.2}} {
		if !inside(g, p) {
			t.Errorf("%v is within 1 of the diamond but outside the grown hull", p)
		}
	}
}

// inside reports whether p is inside (or on) the convex polygon c
// (counter-clockwise in screen coordinates, as hull returns).
func inside(c Polygon, p Point) bool {
	for i := range c {
		a, b := c[i], c[(i+1)%len(c)]
		if (b.X-a.X)*(p.Y-a.Y)-(b.Y-a.Y)*(p.X-a.X) < -1e-9 {
			return false
		}
	}
	return true
}

func TestClipRect(t *testing.T) {
	tri := Polygon{{-10, 5}, {20, 5}, {5, 30}}
	c := clipRect(tri, Rect{0, 0, 10, 10})
	b := c.Bounds()
	if b.X != 0 || b.Y != 5 || b.X+b.W != 10 || b.Y+b.H != 10 {
		t.Fatalf("clipped bounds = %+v", b)
	}
	if out := clipRect(tri, Rect{100, 100, 5, 5}); len(out) != 0 {
		t.Fatalf("disjoint clip = %v", out)
	}
}

func TestMapChainRotatedFrame(t *testing.T) {
	// A 200x100 frame viewport turned 90 degrees and halved, placed at
	// (300, 50): the frame's x axis runs down, its y axis runs left.
	m := frameMap{o: Point{300, 50}, a: Point{0, 100}, b: Point{-50, 0}, w: 200, h: 100}
	p := mapChain(Rect{10, 10, 20, 10}.Polygon(), []frameMap{m})
	b := p.Bounds()
	want := Rect{300 - 10, 50 + 5, 5, 10}
	if math.Abs(b.X-want.X) > 1e-9 || math.Abs(b.Y-want.Y) > 1e-9 || math.Abs(b.W-want.W) > 1e-9 || math.Abs(b.H-want.H) > 1e-9 {
		t.Fatalf("mapped bounds = %+v, want %+v", b, want)
	}
	// Parts outside the frame's viewport are cut off.
	p = mapChain(Rect{190, -50, 100, 100}.Polygon(), []frameMap{m})
	if b := p.Bounds(); b.H > 5+1e-9 || b.W > 25+1e-9 {
		t.Fatalf("not clipped to the frame: %+v", b)
	}
	if p := mapChain(Rect{500, 500, 10, 10}.Polygon(), []frameMap{m}); p != nil {
		t.Fatalf("an area outside the frame was mapped: %v", p)
	}
}

func newCanvas(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	return img
}

func masked(img *image.RGBA, x, y int) bool { return img.RGBAAt(x, y) == MaskColor }

func TestMaskImageMapping(t *testing.T) {
	// A capture of the page area (100,200)-(300,300) at 2 device pixels
	// per CSS pixel.
	img := newCanvas(400, 200)
	m := MappingFor(Rect{100, 200, 200, 100}, img.Bounds())
	if m.ScaleX != 2 || m.ScaleY != 2 {
		t.Fatalf("scale = %v,%v", m.ScaleX, m.ScaleY)
	}
	n := MaskImage(img, []Polygon{Rect{150, 250, 10, 5}.Polygon(), Rect{0, 0, 10, 10}.Polygon()}, m, 0)
	if n != 1 {
		t.Fatalf("%d polygons painted, want 1 (the other is outside)", n)
	}
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			in := x >= 100 && x < 120 && y >= 100 && y < 110
			if masked(img, x, y) != in {
				t.Fatalf("pixel (%d,%d) masked=%v, want %v", x, y, masked(img, x, y), in)
			}
		}
	}
	// The pad is in CSS pixels: 3 CSS px are 6 image pixels.
	img = newCanvas(400, 200)
	MaskImage(img, []Polygon{Rect{150, 250, 10, 5}.Polygon()}, m, 3)
	if !masked(img, 94, 94) || masked(img, 93, 100) || !masked(img, 125, 115) || masked(img, 126, 100) {
		t.Fatal("pad not applied in CSS pixels")
	}
}

func TestMaskImageNonFinite(t *testing.T) {
	img := newCanvas(20, 20)
	MaskImage(img, []Polygon{{{math.NaN(), 0}, {1, 1}, {2, 2}}}, MappingFor(Rect{0, 0, 20, 20}, img.Bounds()), 0)
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			if !masked(img, x, y) {
				t.Fatal("a polygon that cannot be placed must cover the whole image")
			}
		}
	}
}

// checkCoverage asserts every pixel whose centre lies in the (convex)
// polygon is painted, and nothing beyond its bounds plus pad and one
// pixel is.
func checkCoverage(t testing.TB, img *image.RGBA, poly Polygon, pad float64) {
	h := hull(poly)
	b := poly.Bounds()
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			c := Point{float64(x) + 0.5, float64(y) + 0.5}
			if len(h) >= 3 && inside(h, c) && !masked(img, x, y) {
				t.Fatalf("pixel (%d,%d) inside %v not painted", x, y, poly)
			}
			far := c.X < b.X-pad-1.5 || c.X > b.X+b.W+pad+1.5 || c.Y < b.Y-pad-1.5 || c.Y > b.Y+b.H+pad+1.5
			if far && masked(img, x, y) {
				t.Fatalf("pixel (%d,%d) far from %v painted", x, y, poly)
			}
		}
	}
}

func TestMaskImageRandomQuads(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 300; i++ {
		img := newCanvas(64, 48)
		cx, cy := r.Float64()*80-8, r.Float64()*64-8
		w, h, a := r.Float64()*30+0.1, r.Float64()*20+0.1, r.Float64()*math.Pi
		poly := rotRect(cx, cy, w, h, a)
		pad := float64(r.IntN(3))
		MaskImage(img, []Polygon{poly}, MappingFor(Rect{0, 0, 64, 48}, img.Bounds()), pad)
		checkCoverage(t, img, poly, pad)
	}
}

func rotRect(cx, cy, w, h, a float64) Polygon {
	s, c := math.Sincos(a)
	var out Polygon
	for _, p := range []Point{{-w / 2, -h / 2}, {w / 2, -h / 2}, {w / 2, h / 2}, {-w / 2, h / 2}} {
		out = append(out, Point{cx + p.X*c - p.Y*s, cy + p.X*s + p.Y*c})
	}
	return out
}

func FuzzMaskImage(f *testing.F) {
	f.Add(10.0, 10.0, 20.0, 5.0, 0.3, 2.0, 1.0)
	f.Add(-1e9, 1e9, 1e-9, 1e12, 3.0, 0.0, 0.25)
	f.Fuzz(func(t *testing.T, cx, cy, w, h, a, pad, scale float64) {
		for _, v := range []float64{cx, cy, w, h, a, pad, scale} {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return
			}
		}
		if math.Abs(cx) > 1e6 || math.Abs(cy) > 1e6 || math.Abs(w) > 1e6 || math.Abs(h) > 1e6 {
			return
		}
		pad = math.Mod(math.Abs(pad), 20)
		if scale = math.Abs(scale); scale < 0.05 || scale > 8 {
			scale = 1
		}
		img := newCanvas(48, 40)
		clip := Rect{0, 0, 48 / scale, 40 / scale}
		poly := rotRect(cx, cy, math.Abs(w), math.Abs(h), a)
		MaskImage(img, []Polygon{poly}, MappingFor(clip, img.Bounds()), pad)
		ip := make(Polygon, len(poly))
		for i, p := range poly {
			ip[i] = Point{p.X * scale, p.Y * scale}
		}
		checkCoverage(t, img, ip, math.Max(pad*scale, 1))
	})
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name  string
		attrs map[string]string
		want  string
	}{
		{"INPUT", map[string]string{"type": "password"}, KindPassword},
		{"input", map[string]string{"type": " PassWord "}, KindPassword},
		{"INPUT", map[string]string{"type": "text", "autocomplete": "current-password"}, KindPassword},
		{"INPUT", map[string]string{"autocomplete": "one-time-code"}, KindOTP},
		{"INPUT", map[string]string{"maxlength": "1", "inputmode": "numeric"}, KindOTP},
		{"INPUT", map[string]string{"type": "tel", "name": "smsCode"}, KindOTP},
		{"INPUT", map[string]string{"id": "otp-3"}, KindOTP},
		{"INPUT", map[string]string{"name": "totp"}, KindOTP},
		{"INPUT", map[string]string{"placeholder": "Enter your PIN"}, KindOTP},
		{"INPUT", map[string]string{"placeholder": "Search pins"}, ""},
		{"INPUT", map[string]string{"name": "spinner"}, ""},
		{"INPUT", map[string]string{"type": "email", "name": "otp"}, ""},
		{"INPUT", map[string]string{"type": "checkbox", "maxlength": "1"}, ""},
		{"INPUT", map[string]string{"type": "text", "name": "q"}, ""},
		{"INPUT", map[string]string{"type": "text", "name": "userPwd"}, KindPassword},
		{"INPUT", map[string]string{"name": "pass"}, KindPassword},
		{"INPUT", map[string]string{"id": "new_password_confirm"}, KindPassword},
		{"INPUT", map[string]string{"type": "text", "name": "passenger"}, ""},
		{"INPUT", map[string]string{"type": "text", "name": "compass"}, ""},
		{"INPUT", map[string]string{"type": "email", "name": "password"}, ""},
		{"TEXTAREA", map[string]string{"name": "otp"}, ""},
		{"DIV", map[string]string{"type": "password"}, ""},
	}
	for _, c := range cases {
		if got := classify(c.name, c.attrs); got != c.want {
			t.Errorf("classify(%s %v) = %q, want %q", c.name, c.attrs, got, c.want)
		}
	}
}

func TestMeasurementSame(t *testing.T) {
	a := &Measurement{Viewport: Rect{0, 10, 100, 100}, Regions: []Region{{KindPassword, Rect{1, 2, 3, 4}.Polygon()}}}
	b := &Measurement{Viewport: Rect{0, 10, 100, 100}, Regions: []Region{{KindPassword, Rect{1.3, 2, 3, 4}.Polygon()}}}
	if !a.same(b, moveTolerance) {
		t.Error("a sub-pixel shift counted as a move")
	}
	b.Regions[0].Poly = Rect{2, 2, 3, 4}.Polygon()
	if a.same(b, moveTolerance) {
		t.Error("a one-pixel move was missed")
	}
	c := &Measurement{Viewport: Rect{0, 11, 100, 100}, Regions: a.Regions}
	if a.same(c, moveTolerance) {
		t.Error("a scroll was missed")
	}
	d := &Measurement{Viewport: a.Viewport}
	if a.same(d, moveTolerance) {
		t.Error("a field that disappeared was missed")
	}
}

func TestNeedsDecode(t *testing.T) {
	o := Options{MaskPad: 4}
	p := plan{clip: Rect{0, 0, 100, 100}, tiles: []Rect{{0, 0, 100, 100}}}
	if needsDecode(o, p, nil) {
		t.Error("nothing to paint, one strip: decode needed")
	}
	if !needsDecode(o, p, []Region{{Poly: Rect{102, 50, 10, 10}.Polygon()}}) {
		t.Error("a field whose padded box reaches the clip was ignored")
	}
	if needsDecode(o, p, []Region{{Poly: Rect{110, 50, 10, 10}.Polygon()}}) {
		t.Error("a field well outside the clip forced a decode")
	}
	p.tiles = append(p.tiles, Rect{0, 100, 100, 1})
	if !needsDecode(o, p, nil) {
		t.Error("strips need stitching")
	}
}

func TestPlanScaleAndStrips(t *testing.T) {
	o := Options{Scope: ScopeFull, MaxDim: 1000}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	m := metrics{viewport: Rect{0, 0, 1000, 800}, content: Rect{0, 0, 1000, 40000}, dpr: 2}
	p, err := planCapture(nil, nil, o, m)
	if err != nil {
		t.Fatal(err)
	}
	if !p.truncated || p.clip.H != DefaultMaxFullHeight || !p.beyond {
		t.Errorf("plan %+v", p)
	}
	if got := p.clip.H * p.scale * m.dpr; got > 1000 {
		t.Errorf("browser output height %.1f over the cap", got)
	}
	var sum float64
	for _, tl := range p.tiles {
		if tl.H*p.scale*m.dpr > tileDevicePixels+1e-6 {
			t.Errorf("strip %+v too tall", tl)
		}
		sum += tl.H
	}
	if sum != p.clip.H {
		t.Errorf("strips cover %.1f of %.1f", sum, p.clip.H)
	}
	o = Options{Scope: ScopeElement, Area: &Rect{-50, 790, 100, 100}}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	p, err = planCapture(nil, nil, o, m)
	if err != nil {
		t.Fatal(err)
	}
	if p.clip.X != 0 || p.clip.Y != 786 || !p.beyond {
		t.Errorf("area plan %+v", p)
	}
	huge := Options{Scope: ScopeElement, Area: &Rect{0, 0, 1e7, 1e7}, MaxDim: 1000}
	if err := huge.normalize(); err != nil {
		t.Fatal(err)
	}
	if p, err := planCapture(nil, nil, huge, metrics{viewport: Rect{0, 0, 1000, 800}, content: Rect{0, 0, 1e7, 1e7}, dpr: 1}); err != nil ||
		!p.cut || p.scale < minScale || p.clip.W*p.scale > 1000 || p.clip.H*p.scale > 1000 {
		t.Errorf("huge area plan %+v, %v", p, err)
	}
	o.Area = &Rect{5000, 5000, 10, 10}
	m.content = Rect{0, 0, 1000, 800}
	if _, err := planCapture(nil, nil, o, m); !errors.Is(err, ErrNotRendered) {
		t.Errorf("an area outside the page: %v", err)
	}
}

func TestFitSize(t *testing.T) {
	o := Options{MaxWidth: 100, MaxHeight: 50}
	for _, c := range []struct{ w, h, ww, wh int }{
		{80, 40, 80, 40}, {200, 50, 100, 25}, {100, 200, 25, 50}, {1, 10000, 1, 50},
	} {
		if w, h := fitSize(o, c.w, c.h); w != c.ww || h != c.wh {
			t.Errorf("fitSize(%d,%d) = %d,%d want %d,%d", c.w, c.h, w, h, c.ww, c.wh)
		}
	}
}

func noisy(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	r := rand.New(rand.NewPCG(3, 4))
	for i := range img.Pix {
		img.Pix[i] = byte(r.IntN(256))
	}
	return img
}

func TestEncodeWithin(t *testing.T) {
	img := noisy(400, 300)
	data, f, out, notes, err := encodeWithin(img, PNG, 80, 60000)
	if err != nil {
		t.Fatal(err)
	}
	if f != JPEG || len(data) > 60000 || len(notes) == 0 {
		t.Errorf("format %s, %d bytes, notes %v", f, len(data), notes)
	}
	if out.Bounds().Dx() > 400 {
		t.Errorf("grew to %v", out.Bounds())
	}
	if _, _, _, _, err := encodeWithin(img, JPEG, 80, 10); !errors.Is(err, ErrTooLarge) {
		t.Errorf("impossible budget: %v", err)
	}
	data, f, _, notes, err = encodeWithin(img, PNG, 80, 0)
	if err != nil || f != PNG || notes != nil {
		t.Fatalf("no budget: %s %v %v", f, notes, err)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

func TestResizeKeepsMaskSolid(t *testing.T) {
	img := newCanvas(200, 200)
	MaskImage(img, []Polygon{Rect{40, 40, 120, 120}.Polygon()}, MappingFor(Rect{0, 0, 200, 200}, img.Bounds()), 0)
	small := resize(img, 50, 50)
	// Well inside the masked square nothing but the mask colour remains.
	for y := 14; y < 36; y++ {
		for x := 14; x < 36; x++ {
			c := small.RGBAAt(x, y)
			if c != (color.RGBA{0x1f, 0x1f, 0x1f, 0xff}) {
				t.Fatalf("pixel (%d,%d) = %v after scaling", x, y, c)
			}
		}
	}
}

func webpVP8X(w, h int) []byte {
	b := make([]byte, 30)
	copy(b, "RIFF")
	copy(b[8:], "WEBPVP8X")
	w, h = w-1, h-1
	b[24], b[25], b[26] = byte(w), byte(w>>8), byte(w>>16)
	b[27], b[28], b[29] = byte(h), byte(h>>8), byte(h>>16)
	return b
}

func TestWebpSize(t *testing.T) {
	if w, h, ok := webpSize(webpVP8X(1280, 20000)); !ok || w != 1280 || h != 20000 {
		t.Errorf("VP8X: %d %d %v", w, h, ok)
	}
	lossy := make([]byte, 30)
	copy(lossy, "RIFF")
	copy(lossy[8:], "WEBPVP8 ")
	lossy[23], lossy[24], lossy[25] = 0x9d, 0x01, 0x2a
	binary.LittleEndian.PutUint16(lossy[26:], 640)
	binary.LittleEndian.PutUint16(lossy[28:], 480)
	if w, h, ok := webpSize(lossy); !ok || w != 640 || h != 480 {
		t.Errorf("VP8: %d %d %v", w, h, ok)
	}
	ll := make([]byte, 30)
	copy(ll, "RIFF")
	copy(ll[8:], "WEBPVP8L")
	ll[20] = 0x2f
	binary.LittleEndian.PutUint32(ll[21:], uint32(99)|uint32(49)<<14)
	if w, h, ok := webpSize(ll); !ok || w != 100 || h != 50 {
		t.Errorf("VP8L: %d %d %v", w, h, ok)
	}
	for _, b := range [][]byte{nil, []byte("RIFF"), make([]byte, 40)} {
		if _, _, ok := webpSize(b); ok {
			t.Errorf("garbage %q accepted", b)
		}
	}
}

func FuzzWebpSize(f *testing.F) {
	f.Add(webpVP8X(10, 10))
	f.Add([]byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00\x2f\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) {
		w, h, ok := webpSize(b)
		if ok && (w <= 0 || h <= 0 || w > 1<<24 || h > 1<<24) {
			t.Fatalf("size %dx%d", w, h)
		}
	})
}

// The boxes painted over for matched nodes: a node's own boxes, those of
// its descendants when it has none, a closed list's box for its option,
// and nothing for a node that is not rendered.
func TestMatchEntries(t *testing.T) {
	strs := []string{"SELECT", "OPTION", "P", "#text", "DIV"}
	d := &domsnapshot.DocumentSnapshot{
		Nodes: &domsnapshot.NodeTreeSnapshot{
			//            0   1  2  3  4  5  6  7
			ParentIndex: []int64{-1, 0, 1, 0, 3, 0, 5, 0},
			NodeName:    []domsnapshot.StringIndex{4, 2, 3, 0, 1, 4, 2, 4},
		},
		Layout: &domsnapshot.LayoutTreeSnapshot{
			NodeIndex: []int64{0, 2, 3, 6},
			Bounds:    []domsnapshot.Rectangle{{0, 0, 800, 600}, {10, 20, 30, 40}, {50, 60, 70, 80}, {5, 5, 0, 0}},
		},
	}
	cases := []struct {
		picked []int
		want   []int
	}{
		{[]int{2}, []int{1}},       // a text node: its own box
		{[]int{1}, []int{1}},       // a paragraph without a box: its text's
		{[]int{4}, []int{2}},       // an option: its list
		{[]int{7}, nil},            // not rendered
		{[]int{2, 1, 2}, []int{1}}, // each once
		{[]int{-1, 99}, nil},
	}
	for _, c := range cases {
		if got := matchEntries(d, strs, c.picked); !slices.Equal(got, c.want) {
			t.Errorf("matchEntries(%v) = %v, want %v", c.picked, got, c.want)
		}
	}
	// An element whose only box is empty draws nothing.
	if got := entryBoxes(d, matchEntries(d, strs, []int{6})); len(got) != 0 {
		t.Errorf("empty box: %v", got)
	}
	if got := entryBoxes(d, []int{2}); len(got) != 1 || got[0] != (Rect{50, 60, 70, 80}) {
		t.Errorf("entryBoxes = %v", got)
	}
}
