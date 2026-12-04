package shot

import (
	"image"
	"image/color"
	"image/draw"
	"math"
)

// MaskColor is the opaque fill painted over sensitive areas.
var MaskColor = color.RGBA{R: 0x1f, G: 0x1f, B: 0x1f, A: 0xff}

// DefaultPad is how far, in CSS pixels, a mask reaches beyond the outline
// of a sensitive element (focus rings, borders, anti-aliased edges).
const DefaultPad = 4.0

// Mapping turns page coordinates (CSS pixels of the top-level document)
// into pixels of one captured image: image = (page − Clip origin) × Scale.
// Scale is the image size divided by the clip size, so it already holds
// the device pixel ratio and any capture scale.
type Mapping struct {
	Clip   Rect
	ScaleX float64
	ScaleY float64
}

// MappingFor returns the mapping of an image of size b captured with clip.
func MappingFor(clip Rect, b image.Rectangle) Mapping {
	m := Mapping{Clip: clip, ScaleX: 1, ScaleY: 1}
	if clip.W > 0 {
		m.ScaleX = float64(b.Dx()) / clip.W
	}
	if clip.H > 0 {
		m.ScaleY = float64(b.Dy()) / clip.H
	}
	return m
}

// ToImage maps a page point to image coordinates (relative to the image's
// origin).
func (m Mapping) ToImage(p Point) Point {
	return Point{(p.X - m.Clip.X) * m.ScaleX, (p.Y - m.Clip.Y) * m.ScaleY}
}

// MaskImage paints MaskColor over every polygon (page CSS pixels), each
// grown by pad CSS pixels, on img captured with mapping m. Every pixel that
// the grown polygon touches, even in part, is painted. It returns how many
// polygons covered at least one pixel of img.
func MaskImage(img draw.Image, polys []Polygon, m Mapping, pad float64) int {
	b := img.Bounds()
	src := image.NewUniform(MaskColor)
	n := 0
	for _, p := range polys {
		if len(p) == 0 {
			continue
		}
		if !p.finite() {
			// A broken outline cannot be placed: paint the whole image
			// rather than guess.
			draw.Draw(img, b, src, image.Point{}, draw.Src)
			n++
			continue
		}
		q := make(Polygon, len(p))
		for i, pt := range p {
			ip := m.ToImage(pt)
			q[i] = Point{ip.X + float64(b.Min.X), ip.Y + float64(b.Min.Y)}
		}
		// Grow in image pixels; a scale below one must not shrink the pad
		// under one pixel.
		g := pad * math.Max(m.ScaleX, m.ScaleY)
		if pad > 0 && g < 1 {
			g = 1
		}
		if fillConvex(img, grow(q, g), src) {
			n++
		}
	}
	return n
}

// fillConvex paints every pixel of img that the convex polygon p touches.
// It reports whether any pixel was painted.
func fillConvex(img draw.Image, p Polygon, src image.Image) bool {
	if len(p) == 0 {
		return false
	}
	b := img.Bounds()
	bb := p.Bounds()
	y0, y1 := toInt(math.Floor(bb.Y)), toInt(math.Ceil(bb.Y+bb.H))
	if y1 == y0 {
		y1++ // a flat outline still touches one row
	}
	y0, y1 = max(y0, b.Min.Y), min(y1, b.Max.Y)
	painted := false
	wide := Rect{X: bb.X - 1, W: bb.W + 2}
	for y := y0; y < y1; y++ {
		band := wide
		band.Y, band.H = float64(y), 1
		row := p
		if len(p) >= 3 {
			row = clipRect(p, band)
		}
		if len(row) == 0 {
			continue
		}
		rb := row.Bounds()
		x0, x1 := toInt(math.Floor(rb.X)), toInt(math.Ceil(rb.X+rb.W))
		if x1 == x0 {
			x1++
		}
		x0, x1 = max(x0, b.Min.X), min(x1, b.Max.X)
		if x1 <= x0 {
			continue
		}
		draw.Draw(img, image.Rect(x0, y, x1, y+1), src, image.Point{}, draw.Src)
		painted = true
	}
	return painted
}

// toInt converts v to an int, saturating far outside any image.
func toInt(v float64) int {
	const lim = 1 << 30
	switch {
	case v != v || v < -lim:
		return -lim
	case v > lim:
		return lim
	}
	return int(v)
}
