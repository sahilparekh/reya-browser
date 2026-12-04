package shot

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"math"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
)

// encodeWithin keeps scaling a wide, short image (a banner or a single
// element) down until it fits, instead of refusing it because its short
// side is already small.
func TestReviewEncodeWithinShrinksShortWideImage(t *testing.T) {
	img := noisy(3000, 60)
	q40, err := encode(img, JPEG, 40)
	if err != nil {
		t.Fatal(err)
	}
	limit := len(q40) / 3
	data, _, out, _, err := encodeWithin(img, JPEG, 80, limit)
	if err != nil {
		t.Fatalf("a 3000x60 image that fits at half size was refused: %v", err)
	}
	if len(data) > limit || out.Bounds().Dx() >= 3000 {
		t.Errorf("%d bytes (limit %d), %v", len(data), limit, out.Bounds())
	}
}

// decode checks the size declared in the image header first: a PNG that
// declares 8000x8000 pixels (64 million, twice the default capture cap)
// and carries no pixel data is refused before the decoder allocates it.
func TestReviewDecodeRefusesDeclaredSize(t *testing.T) {
	data := declaredPNG(8000, 8000)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := decode(data, PNG)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("a PNG without pixel data decoded")
	}
	if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 64 {
		t.Errorf("decoding an empty 8000x8000 PNG allocated %d MiB", mib)
	}
}

// A field that a "show password" toggle turned from a password input into
// a text input is still masked when its name or id says password.
func TestReviewToggledPasswordFieldByName(t *testing.T) {
	for _, attrs := range []map[string]string{
		{"type": "text", "name": "password"},
		{"type": "text", "id": "login-password"},
		{"type": "text", "name": "passwd"},
	} {
		if got := classify("INPUT", attrs); got != KindPassword {
			t.Errorf("classify(%v) = %q", attrs, got)
		}
	}
}

// An area of ten million by ten million CSS pixels cannot fit the pixel
// cap at the smallest browser-side scale: the plan captures only the part
// that fits, never more pixels than the cap.
func TestReviewPlanScaleFloorKeepsPixelCap(t *testing.T) {
	o := Options{Scope: ScopeElement, Area: &Rect{0, 0, 1e7, 1e7}}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	m := metrics{viewport: Rect{0, 0, 1000, 800}, content: Rect{0, 0, 1e7, 1e7}, dpr: 1}
	p, err := planCapture(nil, nil, o, m)
	if err != nil {
		t.Fatal(err)
	}
	if px := p.clip.W * p.clip.H * p.scale * p.scale; px > float64(o.MaxPixels)*1.05 {
		t.Errorf("planned %.0f pixels, cap %d", px, o.MaxPixels)
	}
}

func declaredPNG(w, h uint32) []byte {
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(typ string, data []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(data)))
		out.Write(l[:])
		out.WriteString(typ)
		out.Write(data)
		c := crc32.NewIEEE()
		c.Write([]byte(typ))
		c.Write(data)
		binary.BigEndian.PutUint32(l[:], c.Sum32())
		out.Write(l[:])
	}
	ih := make([]byte, 13)
	binary.BigEndian.PutUint32(ih[0:], w)
	binary.BigEndian.PutUint32(ih[4:], h)
	ih[8], ih[9] = 8, 6 // 8-bit RGBA
	chunk("IHDR", ih)
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write([]byte{0, 0, 0, 0, 0})
	_ = zw.Close()
	chunk("IDAT", z.Bytes())
	chunk("IEND", nil)
	return out.Bytes()
}

// touched reports whether the open pixel square (x,y) meets the open
// rectangle r (image pixels).
func touched(r Rect, x, y int) bool {
	return r.X < float64(x+1) && r.X+r.W > float64(x) && r.Y < float64(y+1) && r.Y+r.H > float64(y)
}

// Every pixel that a mapped, grown rectangle touches, even by a sliver, is
// painted, at pixel ratios other than one, with fractional scroll offsets
// and with a sub-image whose origin is not zero.
func TestReviewMaskCoversEveryTouchedPixel(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 9))
	for i := 0; i < 2000; i++ {
		scale := []float64{0.37, 0.5, 1, 1.25, 1.5, 2, 2.625, 3}[r.IntN(8)]
		w, h := 40+r.IntN(30), 30+r.IntN(30)
		clip := Rect{r.Float64()*500 - 100, r.Float64()*500 - 100, float64(w) / scale, float64(h) / scale}
		pad := []float64{0, 0, 1, 4}[r.IntN(4)]
		canvas := newCanvas(w+10, h+10)
		img := canvas.SubImage(image.Rect(5, 5, w+5, h+5)).(*image.RGBA)
		// A field of random, often sub-pixel size, partly outside the clip.
		fw, fh := r.Float64()*6+0.001, r.Float64()*6+0.001
		if r.IntN(3) == 0 {
			fh = 0.01
		}
		fx := clip.X - 3 + r.Float64()*(clip.W+6)
		fy := clip.Y - 3 + r.Float64()*(clip.H+6)
		field := Rect{fx, fy, fw, fh}
		m := MappingFor(clip, img.Bounds())
		MaskImage(img, []Polygon{field.Polygon()}, m, pad)
		g := pad * math.Max(m.ScaleX, m.ScaleY)
		if pad > 0 {
			g = math.Max(g, 1)
		}
		want := Rect{(field.X-clip.X)*m.ScaleX - g + 5, (field.Y-clip.Y)*m.ScaleY - g + 5, field.W*m.ScaleX + 2*g, field.H*m.ScaleY + 2*g}
		for y := 0; y < h+10; y++ {
			for x := 0; x < w+10; x++ {
				in := image.Pt(x, y).In(img.Bounds())
				if !in && masked(canvas, x, y) {
					t.Fatalf("painted outside the sub-image at (%d,%d)", x, y)
				}
				// Allow a hair of float slack on exact boundaries.
				strict := Rect{want.X + 1e-6, want.Y + 1e-6, want.W - 2e-6, want.H - 2e-6}
				if in && strict.W > 0 && strict.H > 0 && touched(strict, x, y) && !masked(canvas, x, y) {
					t.Fatalf("case %d: pixel (%d,%d) touched by %+v (scale %v pad %v) not painted", i, x, y, want, scale, pad)
				}
			}
		}
	}
}

// A field whose edge is just outside the image still paints its pad, and
// one that is a sliver inside the first row or column paints it.
func TestReviewMaskAtImageEdges(t *testing.T) {
	img := newCanvas(30, 20)
	m := MappingFor(Rect{0, 0, 30, 20}, img.Bounds())
	MaskImage(img, []Polygon{Rect{-10, 5, 8, 4}.Polygon()}, m, 4) // reaches x=2 only
	if !masked(img, 0, 6) || !masked(img, 1, 6) || masked(img, 3, 6) {
		t.Error("the pad of a field left of the image was not applied")
	}
	img = newCanvas(30, 20)
	MaskImage(img, []Polygon{Rect{-5, -5, 5.01, 5.01}.Polygon()}, m, 0)
	if !masked(img, 0, 0) || masked(img, 1, 0) || masked(img, 0, 1) {
		t.Error("a sliver in the corner pixel was missed or over-painted")
	}
	img = newCanvas(30, 20)
	MaskImage(img, []Polygon{Rect{29.999, 19.999, 50, 50}.Polygon()}, m, 0)
	if !masked(img, 29, 19) {
		t.Error("a sliver in the last pixel was missed")
	}
}

// Degenerate outlines and mappings neither panic nor leave a point or a
// line unpainted.
func TestReviewMaskDegenerate(t *testing.T) {
	img := newCanvas(20, 20)
	m := MappingFor(Rect{0, 0, 20, 20}, img.Bounds())
	MaskImage(img, []Polygon{{{5.5, 5.5}}, {{8, 8}, {8, 8}}, {{10, 12}, {14, 12}}, {}}, m, 0)
	if !masked(img, 5, 5) || !masked(img, 8, 8) || !masked(img, 10, 12) || !masked(img, 13, 12) {
		t.Error("a point or a flat outline was not painted")
	}
	for _, clip := range []Rect{{0, 0, 0, 0}, {0, 0, -5, -5}, {1e300, 1e300, 1, 1}, {0, 0, 1e-300, 1e-300}, {math.Inf(1), 0, 1, 1}} {
		img := newCanvas(10, 10)
		mp := MappingFor(clip, img.Bounds())
		MaskImage(img, []Polygon{Rect{1, 1, 3, 3}.Polygon(), Rect{-1e18, -1e18, 2e18, 2e18}.Polygon()}, mp, 4)
	}
	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	MaskImage(empty, []Polygon{Rect{0, 0, 5, 5}.Polygon()}, MappingFor(Rect{0, 0, 5, 5}, empty.Bounds()), 4)
}

// pngTile encodes an opaque white tile of w by h pixels.
func pngTile(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, newCanvas(w, h)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// finish paints strips that the browser rounded differently from the CSS
// clip: every field is covered in each strip with that strip's own
// mapping, the reported boxes contain everything painted, and the result
// is as large as the strips together.
func TestReviewFinishMasksAcrossRoundedStrips(t *testing.T) {
	const dpr = 1.37
	clip := Rect{0, 0, 60, 25}
	tiles := []Rect{{0, 0, 60, 10.5}, {0, 10.5, 60, 10.5}, {0, 21, 60, 4}}
	var ts []tile
	for _, c := range tiles {
		ts = append(ts, tile{clip: c, fmt: PNG, data: pngTile(t, int(math.Round(c.W*dpr)), int(math.Round(c.H*dpr)))})
	}
	field := Rect{10, 9.2, 12, 3} // spans the first seam
	field2 := Rect{30, 20.5, 6, 3.5}
	o := Options{Scope: ScopeFull, Format: PNG, MaskPad: -1}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	meas := &Measurement{Regions: []Region{{KindPassword, field.Polygon()}, {KindFlagged, field2.Polygon()}}}
	p := plan{clip: clip, tiles: tiles}
	img, err := finish(o, p, meas, ts)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := png.Decode(bytes.NewReader(img.Data))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Bounds().Dx() != img.Width || dec.Bounds().Dy() != img.Height || img.Height != 14+14+5 {
		t.Fatalf("size %v, reported %dx%d", dec.Bounds(), img.Width, img.Height)
	}
	rgba := toRGBA(dec)
	// Check each field against the mapping of the strip(s) it lies in.
	y0 := 0
	for i, c := range tiles {
		h := int(math.Round(c.H * dpr))
		w := int(math.Round(c.W * dpr))
		m := MappingFor(c, image.Rect(0, 0, w, h))
		for _, f := range []Rect{field, field2} {
			vis := f.Intersect(c)
			if vis.Empty() {
				continue
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					want := Rect{(vis.X - c.X) * m.ScaleX, (vis.Y - c.Y) * m.ScaleY, vis.W * m.ScaleX, vis.H * m.ScaleY}
					if touched(Rect{want.X + 1e-6, want.Y + 1e-6, want.W - 2e-6, want.H - 2e-6}, x, y) && !masked(rgba, x, y+y0) {
						t.Errorf("strip %d: pixel (%d,%d) of field %+v not painted", i, x, y, f)
					}
				}
			}
		}
		y0 += h
	}
	// Everything painted lies inside a reported box.
	for y := 0; y < img.Height; y++ {
		for x := 0; x < img.Width; x++ {
			if !masked(rgba, x, y) {
				continue
			}
			in := false
			for _, r := range img.Masked {
				in = in || image.Pt(x, y).In(r)
			}
			if !in {
				t.Fatalf("painted pixel (%d,%d) is outside every reported box %v", x, y, img.Masked)
			}
		}
	}
}

// With a pixel ratio of 1.5 and a scrolled page, a viewport capture that
// goes through finish masks the field at its page position, and the output
// is scaled down with the mask still solid and the boxes scaled with it.
func TestReviewFinishScrolledScaledViewport(t *testing.T) {
	clip := Rect{40.5, 300.25, 120, 80}
	w, h := 180, 120
	tl := tile{clip: clip, fmt: PNG, data: pngTile(t, w, h)}
	field := Rect{70.2, 330.6, 30, 12.4}
	o := Options{Scope: ScopeViewport, Format: PNG, MaskPad: 2, MaxWidth: 90}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	meas := &Measurement{Regions: []Region{{KindPassword, field.Polygon()}}}
	img, err := finish(o, plan{clip: clip, tiles: []Rect{clip}}, meas, []tile{tl})
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != 90 || img.Height != 60 {
		t.Fatalf("size %dx%d", img.Width, img.Height)
	}
	dec, _ := png.Decode(bytes.NewReader(img.Data))
	rgba := toRGBA(dec)
	// The core of the field (inside, away from the filtered edge) in the
	// scaled image.
	sx, sy := 90/clip.W, 60/clip.H
	for y := int((field.Y-clip.Y)*sy) + 2; y < int((field.Y+field.H-clip.Y)*sy)-2; y++ {
		for x := int((field.X-clip.X)*sx) + 2; x < int((field.X+field.W-clip.X)*sx)-2; x++ {
			if !masked(rgba, x, y) {
				t.Fatalf("pixel (%d,%d) of the field shows through", x, y)
			}
		}
	}
	if len(img.Masked) != 1 {
		t.Fatalf("boxes %v", img.Masked)
	}
	b := img.Masked[0]
	if b.Min.X > int((field.X-clip.X)*sx) || b.Max.X < int(math.Ceil((field.X+field.W-clip.X)*sx)) ||
		b.Min.Y > int((field.Y-clip.Y)*sy) || b.Max.Y < int(math.Ceil((field.Y+field.H-clip.Y)*sy)) {
		t.Errorf("box %v does not hold the scaled field", b)
	}
}

// A region that does not touch the clip and its padding leaves the browser
// image untouched (no decode), while one just inside paints it.
func TestReviewFinishPassthroughBoundary(t *testing.T) {
	clip := Rect{0, 100, 50, 50}
	data := pngTile(t, 50, 50)
	o := Options{Scope: ScopeViewport, Format: PNG}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	p := plan{clip: clip, tiles: []Rect{clip}}
	far := &Measurement{Regions: []Region{{KindPassword, Rect{0, 40, 50, 20}.Polygon()}}} // ends 40 css px above the clip
	img, err := finish(o, p, far, []tile{{clip: clip, fmt: PNG, data: append([]byte(nil), data...)}})
	if err != nil || !bytes.Equal(img.Data, data) {
		t.Errorf("an unrelated field forced a re-encode (err %v)", err)
	}
	near := &Measurement{Regions: []Region{{KindPassword, Rect{0, 80, 50, 19.5}.Polygon()}}} // ends 0.5 above the clip; the pad reaches the first rows
	img, err = finish(o, p, near, []tile{{clip: clip, fmt: PNG, data: append([]byte(nil), data...)}})
	if err != nil {
		t.Fatal(err)
	}
	dec, _ := png.Decode(bytes.NewReader(img.Data))
	if !masked(toRGBA(dec), 10, 0) {
		t.Error("the pad of a field above the clip did not reach the first row")
	}
}

// The pixel cap and the size caps hold for realistic plans.
func TestReviewPlanCaps(t *testing.T) {
	r := rand.New(rand.NewPCG(11, 12))
	for i := 0; i < 500; i++ {
		o := Options{Scope: ScopeFull, MaxFullHeight: float64(1000 + r.IntN(60000))}
		if r.IntN(2) == 0 {
			o.MaxWidth = 100 + r.IntN(3000)
		}
		if r.IntN(2) == 0 {
			o.MaxHeight = 100 + r.IntN(3000)
		}
		if r.IntN(3) == 0 {
			o.MaxPixels = 1_000_000 + r.IntN(10_000_000)
		}
		if err := o.normalize(); err != nil {
			t.Fatal(err)
		}
		m := metrics{viewport: Rect{0, 0, 400 + float64(r.IntN(2000)), 300 + float64(r.IntN(1000))},
			dpr: []float64{0.25, 1, 1.5, 2, 2.625, 3, 8}[r.IntN(7)]}
		m.content = Rect{0, 0, m.viewport.W + float64(r.IntN(500)), m.viewport.H + float64(r.IntN(100000))}
		p, err := planCapture(nil, nil, o, m)
		if err != nil {
			t.Fatal(err)
		}
		dw, dh := p.clip.W*m.dpr*p.scale, p.clip.H*m.dpr*p.scale
		if o.MaxWidth > 0 && math.Round(dw) > float64(o.MaxWidth) || o.MaxHeight > 0 && math.Round(dh) > float64(o.MaxHeight) {
			t.Fatalf("plan %+v gives %.1fx%.1f over caps %d,%d", p, dw, dh, o.MaxWidth, o.MaxHeight)
		}
		if dw*dh > float64(o.MaxPixels)*1.001 {
			t.Fatalf("plan gives %.0f pixels, cap %d", dw*dh, o.MaxPixels)
		}
		var sum float64
		for _, tl := range p.tiles {
			if tl.H <= 0 || tl.H*m.dpr*p.scale > tileDevicePixels+1e-6 {
				t.Fatalf("bad strip %+v", tl)
			}
			sum += tl.H
		}
		if math.Abs(sum-p.clip.H) > 1e-6 {
			t.Fatalf("strips cover %.3f of %.3f", sum, p.clip.H)
		}
	}
}

// Option normalisation: odd values are replaced, never passed on.
func TestReviewNormalize(t *testing.T) {
	o := Options{Quality: 500, Padding: -3, MaskPad: -1, MaxDim: -5, MaxFullHeight: -1, Attempts: -2}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	if o.Quality != 100 || o.Padding != 0 || o.MaskPad != 0 || o.MaxWidth != 0 || o.MaxFullHeight != DefaultMaxFullHeight || o.Attempts != DefaultAttempts {
		t.Errorf("%+v", o)
	}
	o = Options{MaxDim: 500, MaxWidth: 900, MaxHeight: 100}
	_ = o.normalize()
	if o.MaxWidth != 500 || o.MaxHeight != 100 {
		t.Errorf("MaxDim did not tighten the caps: %+v", o)
	}
	for _, bad := range []Options{{Format: "gif"}, {Scope: "tab"}, {Scope: ScopeElement}} {
		if err := bad.normalize(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// The package functions share no mutable state: parallel masking, scaling
// and encoding of separate images is race free and gives equal results.
func TestReviewConcurrentFinish(t *testing.T) {
	clip := Rect{0, 0, 100, 60}
	data := pngTile(t, 150, 90)
	o := Options{Scope: ScopeViewport, Format: JPEG, MaskPad: 3, MaxWidth: 120, MaxBytes: 1 << 20}
	if err := o.normalize(); err != nil {
		t.Fatal(err)
	}
	meas := &Measurement{Regions: []Region{{KindPassword, Rect{20, 20, 30, 10}.Polygon()}}}
	var wg sync.WaitGroup
	results := make([][]byte, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			img, err := finish(o, plan{clip: clip, tiles: []Rect{clip}}, meas, []tile{{clip: clip, fmt: PNG, data: append([]byte(nil), data...)}})
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = img.Data
		}()
	}
	wg.Wait()
	for i := 1; i < len(results); i++ {
		if !bytes.Equal(results[0], results[i]) {
			t.Fatal("parallel results differ")
		}
	}
}
