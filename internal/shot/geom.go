package shot

import (
	"math"
	"sort"
)

// Point is a position in CSS pixels.
type Point struct{ X, Y float64 }

// Rect is an axis-aligned rectangle in CSS pixels: origin and size.
type Rect struct{ X, Y, W, H float64 }

// Empty reports whether r has no area.
func (r Rect) Empty() bool { return !(r.W > 0 && r.H > 0) }

// Intersect returns the part of r inside o (empty when they do not meet).
func (r Rect) Intersect(o Rect) Rect {
	x0, y0 := math.Max(r.X, o.X), math.Max(r.Y, o.Y)
	x1, y1 := math.Min(r.X+r.W, o.X+o.W), math.Min(r.Y+r.H, o.Y+o.H)
	if x1 <= x0 || y1 <= y0 {
		return Rect{}
	}
	return Rect{x0, y0, x1 - x0, y1 - y0}
}

// Polygon returns r as a four-point polygon.
func (r Rect) Polygon() Polygon {
	return Polygon{{r.X, r.Y}, {r.X + r.W, r.Y}, {r.X + r.W, r.Y + r.H}, {r.X, r.Y + r.H}}
}

// Polygon is a closed outline in CSS pixels. The masking code paints the
// convex hull of its points, so the point order does not matter and a
// polygon is never painted smaller than the shape it outlines.
type Polygon []Point

// Bounds returns the bounding box of p.
func (p Polygon) Bounds() Rect {
	if len(p) == 0 {
		return Rect{}
	}
	x0, y0, x1, y1 := p[0].X, p[0].Y, p[0].X, p[0].Y
	for _, q := range p[1:] {
		x0, y0 = math.Min(x0, q.X), math.Min(y0, q.Y)
		x1, y1 = math.Max(x1, q.X), math.Max(y1, q.Y)
	}
	return Rect{x0, y0, x1 - x0, y1 - y0}
}

// Translate returns p moved by (dx, dy).
func (p Polygon) Translate(dx, dy float64) Polygon {
	out := make(Polygon, len(p))
	for i, q := range p {
		out[i] = Point{q.X + dx, q.Y + dy}
	}
	return out
}

// finite reports whether every coordinate of p is a finite number.
func (p Polygon) finite() bool {
	for _, q := range p {
		if math.IsNaN(q.X) || math.IsNaN(q.Y) || math.IsInf(q.X, 0) || math.IsInf(q.Y, 0) {
			return false
		}
	}
	return true
}

// quadPolygon converts a CDP quad (x1,y1,…,x4,y4) to a polygon.
func quadPolygon(q []float64) Polygon {
	if len(q) < 8 {
		return nil
	}
	return Polygon{{q[0], q[1]}, {q[2], q[3]}, {q[4], q[5]}, {q[6], q[7]}}
}

// hull returns the convex hull of p, counter-clockwise in screen
// coordinates (y down), without repeated points (monotone chain).
func hull(p Polygon) Polygon {
	pts := append(Polygon(nil), p...)
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].X != pts[j].X {
			return pts[i].X < pts[j].X
		}
		return pts[i].Y < pts[j].Y
	})
	// Drop duplicates.
	u := pts[:0]
	for i, q := range pts {
		if i == 0 || q != pts[i-1] {
			u = append(u, q)
		}
	}
	pts = u
	if len(pts) < 3 {
		return pts
	}
	cross := func(o, a, b Point) float64 { return (a.X-o.X)*(b.Y-o.Y) - (a.Y-o.Y)*(b.X-o.X) }
	h := make(Polygon, 0, 2*len(pts))
	for _, q := range pts {
		for len(h) >= 2 && cross(h[len(h)-2], h[len(h)-1], q) <= 0 {
			h = h[:len(h)-1]
		}
		h = append(h, q)
	}
	lower := len(h) + 1
	for i := len(pts) - 2; i >= 0; i-- {
		q := pts[i]
		for len(h) >= lower && cross(h[len(h)-2], h[len(h)-1], q) <= 0 {
			h = h[:len(h)-1]
		}
		h = append(h, q)
	}
	return h[:len(h)-1]
}

// grow returns the convex hull of p enlarged by d on every side: the
// Minkowski sum of the hull with a square of half-side d, which contains
// every point within distance d of p.
func grow(p Polygon, d float64) Polygon {
	if d <= 0 {
		return hull(p)
	}
	pts := make(Polygon, 0, 4*len(p))
	for _, q := range p {
		pts = append(pts, Point{q.X - d, q.Y - d}, Point{q.X + d, q.Y - d}, Point{q.X + d, q.Y + d}, Point{q.X - d, q.Y + d})
	}
	return hull(pts)
}

// clipRect returns the part of the convex polygon p inside r
// (Sutherland–Hodgman against the four edges).
func clipRect(p Polygon, r Rect) Polygon {
	type edge struct {
		in  func(Point) bool
		cut func(a, b Point) Point
	}
	lerpX := func(a, b Point, x float64) Point {
		t := (x - a.X) / (b.X - a.X)
		return Point{x, a.Y + t*(b.Y-a.Y)}
	}
	lerpY := func(a, b Point, y float64) Point {
		t := (y - a.Y) / (b.Y - a.Y)
		return Point{a.X + t*(b.X-a.X), y}
	}
	x0, y0, x1, y1 := r.X, r.Y, r.X+r.W, r.Y+r.H
	edges := []edge{
		{func(q Point) bool { return q.X >= x0 }, func(a, b Point) Point { return lerpX(a, b, x0) }},
		{func(q Point) bool { return q.X <= x1 }, func(a, b Point) Point { return lerpX(a, b, x1) }},
		{func(q Point) bool { return q.Y >= y0 }, func(a, b Point) Point { return lerpY(a, b, y0) }},
		{func(q Point) bool { return q.Y <= y1 }, func(a, b Point) Point { return lerpY(a, b, y1) }},
	}
	out := p
	for _, e := range edges {
		if len(out) == 0 {
			return nil
		}
		in := out
		out = nil
		prev := in[len(in)-1]
		for _, cur := range in {
			switch ci, pi := e.in(cur), e.in(prev); {
			case ci && pi:
				out = append(out, cur)
			case ci && !pi:
				out = append(out, e.cut(prev, cur), cur)
			case !ci && pi:
				out = append(out, e.cut(prev, cur))
			}
			prev = cur
		}
	}
	return out
}

// frameMap maps a cross-site frame's viewport into its parent's viewport.
// The frame's content box is an affine image (scale, rotation, zoom) of
// the frame viewport, so a point (x, y) of the frame lands at
// o + a*x/w + b*y/h, where o, a and b come from three corners of the owner
// element's content quad and w, h is the frame viewport size.
type frameMap struct {
	o, a, b Point
	w, h    float64
}

func (m frameMap) out(pt Point) Point {
	u, v := pt.X/m.w, pt.Y/m.h
	return Point{m.o.X + m.a.X*u + m.b.X*v, m.o.Y + m.a.Y*u + m.b.Y*v}
}

// box is the frame's own viewport, in the frame's coordinates.
func (m frameMap) box() Rect { return Rect{0, 0, m.w, m.h} }

// mapChain maps a polygon given in the innermost frame's viewport out to
// the top-level viewport. At each level the polygon is first clipped to the
// frame's viewport: what lies outside it is not drawn.
func mapChain(p Polygon, chain []frameMap) Polygon {
	for _, m := range chain {
		p = clipRect(hull(p), m.box())
		if len(p) == 0 {
			return nil
		}
		q := make(Polygon, len(p))
		for i, pt := range p {
			q[i] = m.out(pt)
		}
		p = q
	}
	return p
}

// samePolys reports whether a and b outline the same shapes, each point
// within tol.
func samePolys(a, b []Polygon, tol float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if math.Abs(a[i][j].X-b[i][j].X) > tol || math.Abs(a[i][j].Y-b[i][j].Y) > tol {
				return false
			}
		}
	}
	return true
}
