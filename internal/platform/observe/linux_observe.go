//go:build linux

package observe

import (
	"context"
	"errors"
	"fmt"
	"image"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/privacy"
)

// linuxBackend captures Wayland desktops read-only:
//   - displays come from wl_output + xdg-output in registry order, the same order and logical
//     geometry GDK uses, so IDs match MyGo's Screen.Displays() ("0", "1", ...);
//   - pixels come from zwlr_screencopy_v1 (niri, sway, Hyprland, river, ...): no dialog, no files,
//     no clipboard, full resolution, cursor never drawn;
//   - compositors without screencopy (GNOME, KDE) fall back to the xdg-desktop-portal Screenshot API;
//   - on niri, the focused window and output come from niri's IPC socket.
//
// Own-window exclusion is not available on Wayland, so frames report ExclusionUnknown and the
// privacy pipeline's own-window masking / marker scan stay in charge.
type linuxBackend struct {
	mu       sync.Mutex
	nameToID map[string]string
	method   string // "screencopy" or "portal" after the first capture
}

func newPlatformBackend() platformBackend {
	return &linuxBackend{nameToID: map[string]string{}}
}

func hostOS() string   { return runtime.GOOS }
func hostArch() string { return runtime.GOARCH }

func (b *linuxBackend) Name() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.method != "" {
		return "linux-wayland-" + b.method
	}
	return "linux-wayland"
}

// captureTimeoutHint gives the portal fallback room for its D-Bus round trip and PNG decode.
func (b *linuxBackend) captureTimeoutHint() time.Duration { return 6 * time.Second }

func displayIDForOutput(o *waylandOutput) string { return strconv.Itoa(o.Index) }

func displayInfoForOutput(o *waylandOutput) domain.DisplayInfo {
	lr := o.logicalRect()
	pw, ph := o.orientedMode()
	scale := 1.0
	if lr.Width > 0 {
		scale = float64(pw) / lr.Width
	}
	return domain.DisplayInfo{
		ID:   displayIDForOutput(o),
		Name: o.outputLabel(),
		// Frames are delivered already rotated, so physical bounds use the displayed orientation.
		PhysicalBounds:  domain.Rect{X: lr.X * scale, Y: lr.Y * scale, Width: float64(pw), Height: float64(ph)},
		LogicalBounds:   lr,
		ScaleFactor:     scale,
		RotationDegrees: 0,
		IsPrimary:       o.Index == 0,
	}
}

func (b *linuxBackend) Displays(ctx context.Context) ([]domain.DisplayInfo, error) {
	s, err := openWaylandSession(ctx)
	if err != nil {
		return nil, linuxUnsupported(err)
	}
	defer s.Close()
	out := make([]domain.DisplayInfo, 0, len(s.outputs))
	names := map[string]string{}
	for _, o := range s.outputs {
		d := displayInfoForOutput(o)
		out = append(out, d)
		if o.Name != "" {
			names[o.Name] = d.ID
		}
	}
	b.mu.Lock()
	b.nameToID = names
	b.mu.Unlock()
	return out, nil
}

func linuxUnsupported(err error) error {
	if errors.Is(err, errWaylandUnavailable) {
		return fmt.Errorf("%w: Linux capture needs a Wayland session (X11 is not supported yet): %v", ErrUnsupportedPlatform, err)
	}
	return err
}

func (b *linuxBackend) ActiveWindow(ctx context.Context, excludePIDs []int) (domain.WindowIdentity, *domain.WindowIdentity, error) {
	w, err := niriFocusedWindow(ctx)
	if err != nil || w == nil {
		// Not niri (or nothing focused): Wayland gives other clients no focus information.
		return domain.WindowIdentity{}, nil, nil
	}
	if slices.Contains(excludePIDs, w.PID) {
		return domain.WindowIdentity{}, nil, nil
	}
	return w.identity(), nil, nil
}

func (b *linuxBackend) ActiveDisplayID(ctx context.Context, displays []domain.DisplayInfo, _ domain.WindowIdentity) string {
	if name, err := niriFocusedOutputName(ctx); err == nil && name != "" {
		b.mu.Lock()
		id := b.nameToID[name]
		b.mu.Unlock()
		if id != "" {
			return id
		}
	}
	if len(displays) == 1 {
		return displays[0].ID
	}
	for _, d := range displays {
		if d.IsPrimary {
			return d.ID
		}
	}
	return ""
}

func (b *linuxBackend) CaptureDisplays(ctx context.Context, displays []domain.DisplayInfo, _ []int, _ []uint64, _ SensitiveClassifier) ([]privacy.RawDisplayFrame, error) {
	s, err := openWaylandSession(ctx)
	if err != nil {
		return nil, linuxUnsupported(err)
	}
	defer s.Close()
	byID := map[string]*waylandOutput{}
	for _, o := range s.outputs {
		byID[displayIDForOutput(o)] = o
	}
	targets := make([]*waylandOutput, 0, len(displays))
	for _, d := range displays {
		o, ok := byID[d.ID]
		if !ok {
			return nil, fmt.Errorf("%w: display %s disappeared", ErrObservationChanged, d.ID)
		}
		targets = append(targets, o)
	}

	images := map[int]*image.RGBA{}
	method := "screencopy"
	if s.screencopy != 0 && s.shm != 0 {
		for _, o := range targets {
			img, err := s.captureOutput(o)
			if err != nil {
				return nil, err
			}
			images[o.Index] = img
		}
	} else {
		method = "portal"
		shot, err := portalScreenshot(ctx)
		if err != nil {
			return nil, err
		}
		if images, err = cropPortalScreenshot(shot, s.outputs); err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	b.method = method
	b.mu.Unlock()

	frames := make([]privacy.RawDisplayFrame, 0, len(displays))
	for i, d := range displays {
		img, ok := images[targets[i].Index]
		if !ok {
			return nil, fmt.Errorf("observe: the %s capture did not include display %s", method, d.ID)
		}
		frames = append(frames, privacy.RawDisplayFrame{
			Display:   d,
			Image:     img,
			Exclusion: privacy.ExclusionUnknown,
		})
	}
	return frames, nil
}

// maskOwnSurfaces adds masks for Dive's own surfaces, which Wayland cannot exclude from capture:
//   - uiRects: layer surfaces the UI places itself (overlay drawings and border, LiveBar,
//     QuickInput), in desktop logical coordinates;
//   - on niri, the app's toplevel windows on shown workspaces, located through niri IPC.
//
// A frame is ExclusionFallbackMasked only when every own surface on it is accounted for. It stays
// ExclusionUnknown (no upload, nothing sticky) when the UI could not report its surfaces, when the
// compositor gives no way to find the app's toplevels (not niri), or when one of them is tiled
// on that output (niri does not report tiled window positions).
func (b *linuxBackend) maskOwnSurfaces(ctx context.Context, frames []privacy.RawDisplayFrame, excludePIDs []int, uiRects []domain.Rect, uiOK bool) {
	for i := range frames {
		frames[i].Exclusion = privacy.ExclusionUnknown
	}
	if !uiOK {
		return
	}
	windows, werr := niriWindows(ctx)
	workspaces, serr := niriWorkspaces(ctx)
	if werr != nil || serr != nil {
		return
	}
	b.mu.Lock()
	nameToID := maps.Clone(b.nameToID)
	b.mu.Unlock()

	located := map[string][]domain.Rect{} // display ID -> desktop-global rects
	unlocatable := map[string]bool{}
	byID := map[string]domain.DisplayInfo{}
	for _, f := range frames {
		byID[f.Display.ID] = f.Display
	}
	for _, p := range visibleOwnWindows(windows, workspaces, excludePIDs) {
		id, ok := nameToID[p.Output]
		if !ok {
			// An output we have no display for: if it is captured at all, we cannot tell where.
			for _, f := range frames {
				unlocatable[f.Display.ID] = true
			}
			continue
		}
		d, captured := byID[id]
		if !captured {
			continue
		}
		if !p.Located {
			unlocatable[id] = true
			continue
		}
		r := p.Rect
		r.X += d.LogicalBounds.X
		r.Y += d.LogicalBounds.Y
		located[id] = append(located[id], r)
	}

	for i := range frames {
		f := &frames[i]
		if unlocatable[f.Display.ID] {
			continue
		}
		rects := append(slices.Clone(uiRects), located[f.Display.ID]...)
		f.OwnWindowRegions = append(f.OwnWindowRegions, projectLogicalRects(rects, f.Display.LogicalBounds, f.Image.Bounds())...)
		f.Exclusion = privacy.ExclusionFallbackMasked
	}
}

// ownMaskPad covers anti-aliasing, shadows and borders drawn just outside a surface's bounds.
const ownMaskPad = 3

// projectLogicalRects maps desktop-global logical rects onto a display's captured image,
// dropping those that miss the display and rounding outward.
func projectLogicalRects(rects []domain.Rect, display domain.Rect, img image.Rectangle) []image.Rectangle {
	if display.Width <= 0 || display.Height <= 0 || img.Empty() {
		return nil
	}
	sx := float64(img.Dx()) / display.Width
	sy := float64(img.Dy()) / display.Height
	var out []image.Rectangle
	for _, r := range rects {
		if r.Width <= 0 || r.Height <= 0 {
			continue
		}
		x0 := (r.X - display.X - ownMaskPad) * sx
		y0 := (r.Y - display.Y - ownMaskPad) * sy
		x1 := (r.X + r.Width - display.X + ownMaskPad) * sx
		y1 := (r.Y + r.Height - display.Y + ownMaskPad) * sy
		pr := image.Rect(int(math.Floor(x0)), int(math.Floor(y0)), int(math.Ceil(x1)), int(math.Ceil(y1))).Add(img.Min).Intersect(img)
		if !pr.Empty() {
			out = append(out, pr)
		}
	}
	return out
}

func (b *linuxBackend) Close() error { return nil }

// LookupWindow resolves a niri window id ("niri:<id>") to its identity, read-only, so the broker
// can verify focus_window targets. Dive's own windows are never returned.
func (b *linuxBackend) LookupWindow(ctx context.Context, windowID string, excludePIDs []int) (domain.WindowIdentity, error) {
	idStr, ok := strings.CutPrefix(strings.TrimSpace(windowID), "niri:")
	if !ok {
		return domain.WindowIdentity{}, fmt.Errorf("%w: window lookup needs niri window ids", ErrUnsupportedPlatform)
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return domain.WindowIdentity{}, fmt.Errorf("observe: invalid window id %q", windowID)
	}
	windows, err := niriWindows(ctx)
	if err != nil {
		return domain.WindowIdentity{}, err
	}
	for _, w := range windows {
		if w.ID != id {
			continue
		}
		if slices.Contains(excludePIDs, w.PID) {
			return domain.WindowIdentity{}, errors.New("observe: target window belongs to Dive Makeup")
		}
		return w.identity(), nil
	}
	return domain.WindowIdentity{}, errors.New("observe: target window not found")
}
