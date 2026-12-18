package ui

import (
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
)

func covered(rects []domain.Rect, x, y float64) bool {
	for _, r := range rects {
		if x >= r.X && x <= r.X+r.Width && y >= r.Y && y <= r.Y+r.Height {
			return true
		}
	}
	return false
}

var maskBounds = ui.Rect{X: 0, Y: 0, W: 1536, H: 960}

func TestOverlayMaskRectCoversStrokeNotHighlightedContent(t *testing.T) {
	a := dsl.AnnotationCommand{Op: dsl.AnnotRect, Points: []domain.Point{{X: 100, Y: 100}, {X: 300, Y: 180}}}
	m := overlayMaskRects(maskBounds, false, []dsl.AnnotationCommand{a}, nil)
	for _, p := range [][2]float64{{100, 100}, {200, 100}, {300, 140}, {200, 180}, {101, 101}, {298, 178}} {
		if !covered(m, p[0], p[1]) {
			t.Errorf("stroke point %v not masked", p)
		}
	}
	for _, p := range [][2]float64{{200, 140}, {130, 130}, {270, 150}} {
		if covered(m, p[0], p[1]) {
			t.Errorf("highlighted content at %v must stay visible", p)
		}
	}
}

func TestOverlayMaskCircleCoversRingAndHaloNotCenter(t *testing.T) {
	a := dsl.AnnotationCommand{Op: dsl.AnnotCircle, Points: []domain.Point{{X: 500, Y: 400}}, Radius: 40}
	m := overlayMaskRects(maskBounds, false, []dsl.AnnotationCommand{a}, nil)
	for deg := 0.0; deg < 360; deg += 7 {
		rad := deg * math.Pi / 180
		for _, rr := range []float64{40 - 4, 40, 40 + 4, 32} { // halo band and inner ring
			x, y := 500+rr*math.Cos(rad), 400+rr*math.Sin(rad)
			if !covered(m, x, y) {
				t.Fatalf("ring point r=%.0f deg=%.0f not masked", rr, deg)
			}
		}
	}
	if covered(m, 500, 400) || covered(m, 515, 400) {
		t.Fatal("the circled content must stay visible")
	}
}

func TestOverlayMaskLineArrowAndPolyline(t *testing.T) {
	line := dsl.AnnotationCommand{Op: dsl.AnnotLine, Points: []domain.Point{{X: 10, Y: 10}, {X: 210, Y: 110}}}
	poly := dsl.AnnotationCommand{Op: dsl.AnnotPolyline, Points: []domain.Point{{X: 600, Y: 600}, {X: 700, Y: 650}, {X: 650, Y: 750}}}
	m := overlayMaskRects(maskBounds, false, []dsl.AnnotationCommand{line, poly}, nil)
	for i := 0; i <= 50; i++ {
		t0 := float64(i) / 50
		if !covered(m, 10+200*t0, 10+100*t0) {
			t.Fatalf("line point t=%.2f not masked", t0)
		}
		if !covered(m, 700-50*t0, 650+100*t0) {
			t.Fatalf("polyline point t=%.2f not masked", t0)
		}
	}
	lx, ly, rx, ry, ok := arrowHeadWings(10, 10, 210, 110)
	if !ok || !covered(m, float64(lx), float64(ly)) || !covered(m, float64(rx), float64(ry)) {
		t.Fatal("arrowhead wings not masked")
	}
}

func TestOverlayMaskLabelCoversMeasuredCardAndBorder(t *testing.T) {
	a := dsl.AnnotationCommand{Op: dsl.AnnotLabel, Points: []domain.Point{{X: 400, Y: 300}}, Text: "Click Save"}
	shape := func(string, bool, float32) (float32, float32) { return 120, 16 }
	m := overlayMaskRects(maskBounds, true, []dsl.AnnotationCommand{a}, shape)
	card, _, _, _, _ := cardGeometry(maskBounds, a.Points[0], 120, 16, false)
	for _, p := range [][2]float64{
		{float64(card.X), float64(card.Y)}, {float64(card.X + card.W), float64(card.Y + card.H)},
		{float64(card.X + card.W/2), float64(card.Y + card.H/2)},
	} {
		if !covered(m, p[0], p[1]) {
			t.Errorf("card point %v not masked", p)
		}
	}
	for _, p := range [][2]float64{{0, 500}, {1535, 500}, {700, 0}, {700, 959}} {
		if !covered(m, p[0], p[1]) {
			t.Errorf("border point %v not masked", p)
		}
	}
	if covered(m, 700, 500) {
		t.Error("desktop away from Dive's drawings must stay visible")
	}
}

func TestPaintedMasksRetention(t *testing.T) {
	st := NewOverlayStore(1, false)
	t0 := time.Unix(1000, 0)
	old := []domain.Rect{{X: 1, Y: 1, Width: 5, Height: 5}}
	latest := []domain.Rect{{X: 50, Y: 50, Width: 5, Height: 5}}
	st.recordPaintedMasks(old, t0)
	st.recordPaintedMasks(latest, t0.Add(500*time.Millisecond))

	if got := st.PaintedMasks(t0.Add(time.Second), true); len(got) != 2 {
		t.Fatalf("within retention both paints count, got %v", got)
	}
	if got := st.PaintedMasks(t0.Add(10*time.Second), true); len(got) != 1 || got[0] != latest[0] {
		t.Fatalf("a showing overlay keeps its latest paint, got %v", got)
	}
	if got := st.PaintedMasks(t0.Add(10*time.Second), false); len(got) != 0 {
		t.Fatalf("a hidden overlay drops masks after the retention window, got %v", got)
	}
}
