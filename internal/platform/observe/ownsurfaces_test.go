package observe

import (
	"context"
	"image"
	"image/color"
	"testing"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ports"
	"github.com/web-casa/divemakeup/internal/privacy"
)

// maskingFakeBackend behaves like a backend without OS exclusion (Linux): it reports
// ExclusionUnknown and relies on maskOwnSurfaces.
type maskingFakeBackend struct {
	fakeBackend
	gotRects []domain.Rect
	gotOK    bool
	calls    int
}

func (m *maskingFakeBackend) maskOwnSurfaces(_ context.Context, frames []privacy.RawDisplayFrame, _ []int, rects []domain.Rect, ok bool) {
	m.calls++
	m.gotRects, m.gotOK = rects, ok
	for i := range frames {
		frames[i].Exclusion = privacy.ExclusionUnknown
		if ok {
			frames[i].OwnWindowRegions = projectLogicalRectsForTest(rects, frames[i])
			frames[i].Exclusion = privacy.ExclusionFallbackMasked
		}
	}
}

func projectLogicalRectsForTest(rects []domain.Rect, f privacy.RawDisplayFrame) []image.Rectangle {
	var out []image.Rectangle
	for _, r := range rects {
		out = append(out, image.Rect(int(r.X), int(r.Y), int(r.X+r.Width), int(r.Y+r.Height)).Intersect(f.Image.Bounds()))
	}
	return out
}

func newMaskingFake() *maskingFakeBackend {
	return &maskingFakeBackend{fakeBackend: fakeBackend{
		displays: []domain.DisplayInfo{{
			ID: "0", Name: "Panel", IsPrimary: true, ScaleFactor: 1,
			LogicalBounds:  domain.Rect{Width: 320, Height: 180},
			PhysicalBounds: domain.Rect{Width: 320, Height: 180},
		}},
		frames: map[string]*image.RGBA{"0": solidRGBA(320, 180, color.RGBA{R: 250, G: 250, B: 250, A: 255})},
		// fakeBackend maps Unknown to Configured; the masker overrides it, as the Linux backend does.
		exclusion: privacy.ExclusionUnknown,
	}}
}

func pinnedRequest() ports.CaptureRequest {
	return ports.CaptureRequest{SessionID: "s", Epoch: 1, ShareMode: domain.SharePinnedDisplay, AuthorizedDisplayIDs: []string{"0"}}
}

func TestOwnSurfacesUnionBeforeAndAfterCapture(t *testing.T) {
	fb := newMaskingFake()
	obs := newWithBackend(fb, Options{Privacy: privacy.Policy{JPEGQuality: 90}})
	defer obs.Close()
	n := 0
	obs.SetOwnSurfacesProvider(func(context.Context) ([]domain.Rect, bool) {
		n++
		if n == 1 {
			return []domain.Rect{{X: 0, Y: 0, Width: 40, Height: 40}}, true
		}
		return []domain.Rect{{X: 200, Y: 100, Width: 40, Height: 40}}, true
	})
	out, err := obs.CaptureDetailed(context.Background(), pinnedRequest())
	if err != nil {
		t.Fatalf("CaptureDetailed: %v", err)
	}
	if n != 2 || fb.calls != 1 || !fb.gotOK || len(fb.gotRects) != 2 {
		t.Fatalf("provider calls=%d masker calls=%d ok=%v rects=%v; want both queries unioned", n, fb.calls, fb.gotOK, fb.gotRects)
	}
	if out.Exclusion != privacy.ExclusionFallbackMasked {
		t.Fatalf("exclusion %v, want fallback-masked", out.Exclusion)
	}
	health := privacy.NewExclusionHealthMachine(nil)
	gen, _ := health.BeginVerifying()
	if h := health.RecordObservation(gen, out.DisplayRevision, out.Exclusion, out.SelfPollution, nil); h != privacy.HealthDegraded || !health.CanUpload() {
		t.Fatalf("health %v canUpload=%v; a masked Linux frame must allow degraded uploads", h, health.CanUpload())
	}
}

func TestOwnSurfacesMissingProviderIsNotMasked(t *testing.T) {
	fb := newMaskingFake()
	obs := newWithBackend(fb, Options{Privacy: privacy.Policy{JPEGQuality: 90}})
	defer obs.Close()
	out, err := obs.CaptureDetailed(context.Background(), pinnedRequest())
	if err != nil {
		t.Fatalf("CaptureDetailed: %v", err)
	}
	if fb.gotOK || out.Exclusion != privacy.ExclusionUnknown {
		t.Fatalf("ok=%v exclusion=%v; without a provider frames must stay unknown", fb.gotOK, out.Exclusion)
	}
}

func TestOwnSurfacesProviderFailureIsNotMasked(t *testing.T) {
	fb := newMaskingFake()
	obs := newWithBackend(fb, Options{Privacy: privacy.Policy{JPEGQuality: 90}})
	defer obs.Close()
	n := 0
	obs.SetOwnSurfacesProvider(func(context.Context) ([]domain.Rect, bool) {
		n++
		return nil, n == 1 // the second (post-capture) query times out
	})
	out, _ := obs.CaptureDetailed(context.Background(), pinnedRequest())
	if fb.gotOK || out.Exclusion != privacy.ExclusionUnknown {
		t.Fatalf("ok=%v exclusion=%v; a failed query must keep frames unknown", fb.gotOK, out.Exclusion)
	}
}
