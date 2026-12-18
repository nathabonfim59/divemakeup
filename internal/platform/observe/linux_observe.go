//go:build linux

package observe

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"
	"strconv"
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

func (b *linuxBackend) Close() error { return nil }
