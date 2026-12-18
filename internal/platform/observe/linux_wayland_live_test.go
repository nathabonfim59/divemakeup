//go:build linux

package observe

import (
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ports"

	"context"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLiveWaylandScreencopy exercises the real compositor. Opt in with DIVE_LIVE_WAYLAND=1;
// set DIVE_LIVE_WAYLAND_OUT=<dir> to keep the captured PNGs.
func TestLiveWaylandScreencopy(t *testing.T) {
	if os.Getenv("DIVE_LIVE_WAYLAND") != "1" {
		t.Skip("set DIVE_LIVE_WAYLAND=1 to run against the live compositor")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	s, err := openWaylandSession(ctx)
	if err != nil {
		t.Fatalf("openWaylandSession: %v", err)
	}
	defer s.Close()
	t.Logf("session in %v: screencopy=%v (v%d) shm=%v formats=%v", time.Since(start), s.screencopy != 0, s.screencopyV, s.shm != 0, s.shmFormats)
	if len(s.outputs) == 0 {
		t.Fatal("no outputs")
	}
	for _, o := range s.outputs {
		t.Logf("output #%d %q (%s) mode=%dx%d scale=%d transform=%d logical=%+v", o.Index, o.Name, o.outputLabel(), o.ModeW, o.ModeH, o.Scale, o.Transform, o.logicalRect())
		t0 := time.Now()
		img, err := s.captureOutput(o)
		if err != nil {
			t.Fatalf("captureOutput(%s): %v", o.Name, err)
		}
		w, h := o.orientedMode()
		t.Logf("  captured %dx%d in %v", img.Bounds().Dx(), img.Bounds().Dy(), time.Since(t0))
		if img.Bounds().Dx() != int(w) || img.Bounds().Dy() != int(h) {
			t.Errorf("  size %v != oriented mode %dx%d", img.Bounds(), w, h)
		}
		if dir := os.Getenv("DIVE_LIVE_WAYLAND_OUT"); dir != "" {
			f, _ := os.Create(filepath.Join(dir, "output-"+o.Name+".png"))
			_ = png.Encode(f, img)
			_ = f.Close()
		}
	}
}

// TestLiveObserverCapture runs the full Observer (Wayland displays, niri focus, screencopy and the
// privacy pipeline) against the live session. Opt in with DIVE_LIVE_WAYLAND=1.
func TestLiveObserverCapture(t *testing.T) {
	if os.Getenv("DIVE_LIVE_WAYLAND") != "1" {
		t.Skip("set DIVE_LIVE_WAYLAND=1 to run against the live compositor")
	}
	obs := New(Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	displays, err := obs.Displays(ctx)
	if err != nil {
		t.Fatalf("Displays: %v", err)
	}
	for _, d := range displays {
		t.Logf("display %s %q logical=%+v physical=%+v scale=%.3f primary=%v", d.ID, d.Name, d.LogicalBounds, d.PhysicalBounds, d.ScaleFactor, d.IsPrimary)
	}
	win, err := obs.ActiveWindow(ctx, 0)
	t.Logf("active window: id=%s app=%q pid=%d started=%d err=%v", win.WindowID, win.AppID, win.PID, win.ProcessStartUnixNano, err)
	ids := make([]string, 0, len(displays))
	for _, d := range displays {
		ids = append(ids, d.ID)
	}
	// A real niri lookup with a UI-reported LiveBar-sized surface at the top-left.
	obs.SetOwnSurfacesProvider(func(context.Context) ([]domain.Rect, bool) {
		return []domain.Rect{{X: displays[0].LogicalBounds.X + 20, Y: displays[0].LogicalBounds.Y + 20, Width: 300, Height: 60}}, true
	})
	if out, err := obs.CaptureDetailed(ctx, ports.CaptureRequest{SessionID: "live", Epoch: 1, ShareMode: domain.SharePinnedDisplay, AuthorizedDisplayIDs: ids[:1]}); err != nil {
		t.Fatalf("CaptureDetailed: %v", err)
	} else {
		t.Logf("exclusion with own-surface masking: %v", out.Exclusion)
		if dir := os.Getenv("DIVE_LIVE_WAYLAND_OUT"); dir != "" {
			_ = os.WriteFile(filepath.Join(dir, "observation-masked.jpg"), out.Snapshot.EncodedJPEG, 0o600)
		}
	}
	for _, mode := range []struct {
		name string
		req  ports.CaptureRequest
	}{
		{"pinned", ports.CaptureRequest{SessionID: "live", Epoch: 1, ShareMode: domain.SharePinnedDisplay, AuthorizedDisplayIDs: ids[:1]}},
		{"follow-active", ports.CaptureRequest{SessionID: "live", Epoch: 1, ShareMode: domain.ShareFollowActive}},
		{"all", ports.CaptureRequest{SessionID: "live", Epoch: 1, ShareMode: domain.ShareExplicitDisplays, AuthorizedDisplayIDs: ids}},
	} {
		t0 := time.Now()
		snap, err := obs.Capture(ctx, mode.req)
		if err != nil {
			t.Fatalf("%s: Capture: %v", mode.name, err)
		}
		t.Logf("%s: %d-byte JPEG %vx%v, %d tile(s) in %v via %s", mode.name, len(snap.EncodedJPEG), snap.Layout.EncodedSize.Width, snap.Layout.EncodedSize.Height, len(snap.Layout.Tiles), time.Since(t0), obs.backend.Name())
		if dir := os.Getenv("DIVE_LIVE_WAYLAND_OUT"); dir != "" {
			_ = os.WriteFile(filepath.Join(dir, "observation-"+mode.name+".jpg"), snap.EncodedJPEG, 0o600)
		}
	}
}

// TestLivePortalScreenshot exercises the xdg-desktop-portal fallback and the crop onto outputs.
// Opt in with DIVE_LIVE_PORTAL=1.
func TestLivePortalScreenshot(t *testing.T) {
	if os.Getenv("DIVE_LIVE_PORTAL") != "1" {
		t.Skip("set DIVE_LIVE_PORTAL=1 to run against the live xdg-desktop-portal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := openWaylandSession(ctx)
	if err != nil {
		t.Fatalf("openWaylandSession: %v", err)
	}
	defer s.Close()
	t0 := time.Now()
	img, err := portalScreenshot(ctx)
	if err != nil {
		t.Fatalf("portalScreenshot: %v", err)
	}
	t.Logf("portal screenshot %v in %v (app id %q)", img.Bounds(), time.Since(t0), currentPortalAppID())
	crops, err := cropPortalScreenshot(img, s.outputs)
	if err != nil {
		t.Fatalf("crop: %v", err)
	}
	for _, o := range s.outputs {
		c := crops[o.Index]
		if c == nil {
			t.Errorf("output %s missing from crop", o.Name)
			continue
		}
		t.Logf("output #%d %s logical=%+v -> crop %v", o.Index, o.Name, o.logicalRect(), c.Bounds())
		if dir := os.Getenv("DIVE_LIVE_WAYLAND_OUT"); dir != "" {
			f, _ := os.Create(filepath.Join(dir, "portal-"+o.Name+".png"))
			_ = png.Encode(f, c)
			_ = f.Close()
		}
	}
}
