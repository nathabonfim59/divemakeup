package ui

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
)

// Own-surface masks for platforms that cannot exclude Dive's overlay from screen capture (Linux
// Wayland). The overlay records, at paint time, the overlay-local rectangles that cover every
// pixel it draws: strokes as chains of small squares, so the content an outline or circle
// highlights stays visible to the tutor, and label cards whole.

// paintedMaskRetention keeps masks of recent paints, since a paint reaches the screen a frame or
// so after it is recorded and a capture may still show it.
const paintedMaskRetention = 2 * time.Second

type paintedMaskRecord struct {
	at    time.Time
	rects []domain.Rect
}

// textShaper measures label text the way the painter will lay it out.
type textShaper func(text string, platter bool, maxW float32) (w, h float32)

// overlayMaskRects returns overlay-local rectangles covering everything PaintOverlayBorder and
// PaintAnnotations draw for these items within bounds.
func overlayMaskRects(bounds ui.Rect, border bool, items []dsl.AnnotationCommand, shape textShaper) []domain.Rect {
	var out []domain.Rect
	if bounds.W <= 0 || bounds.H <= 0 {
		return nil
	}
	if border {
		bw := float64(overlayBorderWidth) + 1
		x, y, w, h := float64(bounds.X), float64(bounds.Y), float64(bounds.W), float64(bounds.H)
		out = append(out,
			domain.Rect{X: x, Y: y, Width: w, Height: bw},
			domain.Rect{X: x, Y: y + h - bw, Width: w, Height: bw},
			domain.Rect{X: x, Y: y, Width: bw, Height: h},
			domain.Rect{X: x + w - bw, Y: y, Width: bw, Height: h},
		)
	}
	for _, it := range items {
		out = append(out, annotationMaskRects(bounds, it, shape)...)
	}
	return out
}

func annotationMaskRects(bounds ui.Rect, a dsl.AnnotationCommand, shape textShaper) []domain.Rect {
	ox, oy := float64(bounds.X), float64(bounds.Y)
	pt := func(i int) (float64, float64) { return ox + a.Points[i].X, oy + a.Points[i].Y }
	var m strokeMask
	switch a.Op {
	case dsl.AnnotPointer:
		if len(a.Points) < 1 {
			return nil
		}
		tx, ty := pt(0)
		m.circle(tx, ty, 10, 2.5+1)
		m.polyline([][2]float64{{tx, ty}, {tx + 18, ty + 12}, {tx + 10, ty + 14}, {tx + 6, ty + 22}, {tx, ty}}, 2.25+1)
	case dsl.AnnotCircle:
		if len(a.Points) < 1 || !(a.Radius > 0) || math.IsInf(a.Radius, 0) {
			return nil
		}
		cx, cy := pt(0)
		m.circle(cx, cy, a.Radius, float64(overlayHaloWidth)/2+1)
		if a.Radius > 14 {
			m.circle(cx, cy, a.Radius-8, 0.75+1)
		}
	case dsl.AnnotRect:
		if len(a.Points) < 2 {
			return nil
		}
		x0, y0 := pt(0)
		x1, y1 := pt(1)
		x0, x1 = math.Min(x0, x1), math.Max(x0, x1)
		y0, y1 = math.Min(y0, y1), math.Max(y0, y1)
		// Border stroke (inset, rounded radius 6) plus the corner curves; the 14% tint inside is
		// left visible on purpose so the highlighted element stays readable.
		hw := float64(overlayRectStroke) + 1
		const corner = 8
		m.add(x0, y0, x1-x0, hw)
		m.add(x0, y1-hw, x1-x0, hw)
		m.add(x0, y0, hw, y1-y0)
		m.add(x1-hw, y0, hw, y1-y0)
		m.add(x0, y0, corner, corner)
		m.add(x1-corner, y0, corner, corner)
		m.add(x0, y1-corner, corner, corner)
		m.add(x1-corner, y1-corner, corner, corner)
	case dsl.AnnotLine:
		if len(a.Points) < 2 {
			return nil
		}
		x0, y0 := pt(0)
		x1, y1 := pt(1)
		m.polyline([][2]float64{{x0, y0}, {x1, y1}}, float64(overlayHaloWidth-2)/2+1)
		if lx, ly, rx, ry, ok := arrowHeadWings(float32(x0), float32(y0), float32(x1), float32(y1)); ok {
			m.polyline([][2]float64{{float64(lx), float64(ly)}, {x1, y1}, {float64(rx), float64(ry)}}, float64(overlayStrokeWidth)/2+1)
		}
	case dsl.AnnotPolyline:
		if len(a.Points) < 2 {
			return nil
		}
		pts := make([][2]float64, len(a.Points))
		for i := range a.Points {
			pts[i][0], pts[i][1] = pt(i)
		}
		m.polyline(pts, float64(overlayHaloWidth-2)/2+1)
	case dsl.AnnotArc:
		if len(a.Points) < 1 || !(a.Radius > 0) || math.IsInf(a.Radius, 0) || math.IsNaN(a.StartAngle) || math.IsNaN(a.EndAngle) {
			return nil
		}
		sweep := clampArcSweep(a.EndAngle - a.StartAngle)
		cx, cy := pt(0)
		m.arc(cx, cy, a.Radius, a.StartAngle, sweep, float64(overlayHaloWidth-2)/2+1)
	case dsl.AnnotLabel, dsl.AnnotPlatter:
		if len(a.Points) < 1 || a.Text == "" {
			return nil
		}
		platter := a.Op == dsl.AnnotPlatter
		maxW := overlayMaxLabelW
		if bounds.W > 32 && maxW > bounds.W-32 {
			maxW = bounds.W - 32
		}
		var tw, th float32
		if shape != nil {
			tw, th = shape(a.Text, platter, maxW)
		}
		card, _, _, _, _ := cardGeometry(bounds, a.Points[0], tw, th, platter)
		m.add(float64(card.X)-1, float64(card.Y)-1, float64(card.W)+2, float64(card.H)+2)
	}
	return m.rects
}

// strokeMask approximates stroked paths with axis-aligned squares of half-size hw spaced at most
// hw apart, so the union covers a band of half-width hw around the path.
type strokeMask struct{ rects []domain.Rect }

func (m *strokeMask) add(x, y, w, h float64) {
	if w > 0 && h > 0 && !math.IsNaN(x+y+w+h) && !math.IsInf(x+y+w+h, 0) {
		m.rects = append(m.rects, domain.Rect{X: x, Y: y, Width: w, Height: h})
	}
}

func (m *strokeMask) dot(x, y, hw float64) { m.add(x-hw, y-hw, 2*hw, 2*hw) }

func (m *strokeMask) polyline(pts [][2]float64, hw float64) {
	for i := 0; i+1 < len(pts); i++ {
		x0, y0, x1, y1 := pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1]
		n := int(math.Ceil(math.Hypot(x1-x0, y1-y0) / hw))
		n = min(max(n, 1), 4096)
		for k := 0; k <= n; k++ {
			t := float64(k) / float64(n)
			m.dot(x0+(x1-x0)*t, y0+(y1-y0)*t, hw)
		}
	}
	if len(pts) == 1 {
		m.dot(pts[0][0], pts[0][1], hw)
	}
}

func (m *strokeMask) arc(cx, cy, r, startDeg, sweepDeg, hw float64) {
	arcLen := math.Abs(sweepDeg) * math.Pi / 180 * r
	n := int(math.Ceil(arcLen / hw))
	n = min(max(n, 4), 4096)
	pts := make([][2]float64, n+1)
	for k := 0; k <= n; k++ {
		rad := (startDeg + sweepDeg*float64(k)/float64(n)) * math.Pi / 180
		pts[k] = [2]float64{cx + r*math.Cos(rad), cy + r*math.Sin(rad)}
	}
	m.polyline(pts, hw)
}

func (m *strokeMask) circle(cx, cy, r, hw float64) { m.arc(cx, cy, r, 0, 360, hw) }

// recordPaintedMasks stores the overlay-local masks of the frame just painted.
func (o *OverlayStore) recordPaintedMasks(rects []domain.Rect, now time.Time) {
	o.paintMu.Lock()
	defer o.paintMu.Unlock()
	kept := o.painted[:0]
	for _, r := range o.painted {
		if now.Sub(r.at) <= paintedMaskRetention {
			kept = append(kept, r)
		}
	}
	o.painted = append(kept, paintedMaskRecord{at: now, rects: rects})
}

// PaintedMasks returns overlay-local rectangles covering everything the overlay drew in any paint
// of the last two seconds, and in its latest paint when includeLatest (the window is showing).
func (o *OverlayStore) PaintedMasks(now time.Time, includeLatest bool) []domain.Rect {
	if o == nil {
		return nil
	}
	o.paintMu.Lock()
	defer o.paintMu.Unlock()
	var out []domain.Rect
	for i, r := range o.painted {
		if (includeLatest && i == len(o.painted)-1) || now.Sub(r.at) <= paintedMaskRetention {
			out = append(out, r.rects...)
		}
	}
	return out
}
