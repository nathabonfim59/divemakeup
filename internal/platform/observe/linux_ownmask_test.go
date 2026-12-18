//go:build linux

package observe

import (
	"bufio"
	"context"
	"encoding/json"
	"image"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/privacy"
)

// fakeNiri serves niri's IPC protocol (one JSON request per line) from canned replies.
func fakeNiri(t *testing.T, replies map[string]any) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "niri.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req string
				_ = json.Unmarshal(line, &req)
				body, _ := json.Marshal(map[string]any{"Ok": map[string]any{req: replies[req]}})
				_, _ = c.Write(append(body, '\n'))
			}(c)
		}
	}()
	t.Setenv("NIRI_SOCKET", path)
}

func twoDisplayFrames() []privacy.RawDisplayFrame {
	// Display "0": logical 1536x960 at (0,0), captured at 1920x1200 (scale 1.25).
	// Display "1": logical 1920x1080 at (1536,0), captured 1:1.
	return []privacy.RawDisplayFrame{
		{Display: domain.DisplayInfo{ID: "0", LogicalBounds: domain.Rect{Width: 1536, Height: 960}}, Image: image.NewRGBA(image.Rect(0, 0, 1920, 1200))},
		{Display: domain.DisplayInfo{ID: "1", LogicalBounds: domain.Rect{X: 1536, Width: 1920, Height: 1080}}, Image: image.NewRGBA(image.Rect(0, 0, 1920, 1080))},
	}
}

func newMaskBackend() *linuxBackend {
	return &linuxBackend{nameToID: map[string]string{"eDP-1": "0", "DP-7": "1"}}
}

func ws(id uint64, output string, active bool) map[string]any {
	return map[string]any{"id": id, "output": output, "is_active": active}
}

func win(id uint64, pid int, wsID uint64, floatingPos []float64, size []float64) map[string]any {
	layout := map[string]any{"tile_size": size, "tile_pos_in_workspace_view": nil}
	if floatingPos != nil {
		layout["tile_pos_in_workspace_view"] = floatingPos
	}
	return map[string]any{"id": id, "pid": pid, "workspace_id": wsID, "is_floating": floatingPos != nil, "layout": layout}
}

func TestMaskOwnSurfacesNoUIReportStaysUnknown(t *testing.T) {
	fakeNiri(t, map[string]any{"Windows": []any{}, "Workspaces": []any{ws(1, "eDP-1", true)}})
	frames := twoDisplayFrames()
	newMaskBackend().maskOwnSurfaces(context.Background(), frames, []int{42}, nil, false)
	for _, f := range frames {
		if f.Exclusion != privacy.ExclusionUnknown {
			t.Fatalf("display %s: %v, want unknown when the UI could not report its surfaces", f.Display.ID, f.Exclusion)
		}
	}
}

func TestMaskOwnSurfacesWithoutNiriStaysUnknown(t *testing.T) {
	t.Setenv("NIRI_SOCKET", "")
	frames := twoDisplayFrames()
	newMaskBackend().maskOwnSurfaces(context.Background(), frames, []int{42}, nil, true)
	for _, f := range frames {
		if f.Exclusion != privacy.ExclusionUnknown {
			t.Fatalf("display %s: %v, want unknown when toplevels cannot be located", f.Display.ID, f.Exclusion)
		}
	}
}

func TestMaskOwnSurfacesProjectsUIAndFloatingWindows(t *testing.T) {
	fakeNiri(t, map[string]any{
		"Workspaces": []any{ws(1, "eDP-1", true), ws(2, "DP-7", true), ws(3, "DP-7", false)},
		"Windows": []any{
			win(10, 42, 2, []float64{100, 50}, []float64{400, 300}), // Dive, floating on DP-7
			win(11, 42, 3, nil, []float64{800, 600}),                // Dive, tiled on a hidden workspace: ignored
			win(12, 7, 1, nil, []float64{1500, 900}),                // someone else's tiled window
		},
	})
	frames := twoDisplayFrames()
	ui := []domain.Rect{{X: 100, Y: 100, Width: 40, Height: 20}} // a LiveBar on eDP-1
	newMaskBackend().maskOwnSurfaces(context.Background(), frames, []int{42}, ui, true)

	for _, f := range frames {
		if f.Exclusion != privacy.ExclusionFallbackMasked {
			t.Fatalf("display %s: %v, want fallback-masked", f.Display.ID, f.Exclusion)
		}
	}
	// eDP-1 at scale 1.25: (100-3..140+3, 100-3..120+3) logical -> pixels.
	want0 := image.Rect(121, 121, 179, 154)
	if len(frames[0].OwnWindowRegions) != 1 || frames[0].OwnWindowRegions[0] != want0 {
		t.Fatalf("eDP-1 masks %v, want [%v]", frames[0].OwnWindowRegions, want0)
	}
	// DP-7: the floating window at output-relative (100,50) 400x300, plus padding.
	want1 := image.Rect(97, 47, 503, 353)
	if len(frames[1].OwnWindowRegions) != 1 || frames[1].OwnWindowRegions[0] != want1 {
		t.Fatalf("DP-7 masks %v, want [%v]", frames[1].OwnWindowRegions, want1)
	}
}

func TestMaskOwnSurfacesTiledOwnWindowKeepsThatDisplayUnknown(t *testing.T) {
	fakeNiri(t, map[string]any{
		"Workspaces": []any{ws(1, "eDP-1", true), ws(2, "DP-7", true)},
		"Windows":    []any{win(10, 42, 2, nil, []float64{1200, 1000})}, // Dive tiled on DP-7: position unknown
	})
	frames := twoDisplayFrames()
	newMaskBackend().maskOwnSurfaces(context.Background(), frames, []int{42}, nil, true)
	if frames[0].Exclusion != privacy.ExclusionFallbackMasked {
		t.Errorf("eDP-1: %v, want fallback-masked (no Dive window there)", frames[0].Exclusion)
	}
	if frames[1].Exclusion != privacy.ExclusionUnknown {
		t.Errorf("DP-7: %v, want unknown (Dive window there cannot be located)", frames[1].Exclusion)
	}
}

func TestProjectLogicalRectsClipsAndSkipsOtherDisplays(t *testing.T) {
	disp := domain.Rect{X: 1536, Y: 0, Width: 1920, Height: 1080}
	img := image.Rect(0, 0, 3840, 2160) // scale 2
	got := projectLogicalRects([]domain.Rect{
		{X: 0, Y: 0, Width: 100, Height: 100},       // on another display
		{X: 3400, Y: 1050, Width: 200, Height: 100}, // hangs off the bottom-right corner
		{X: 1600, Y: 10, Width: 0, Height: 10},      // empty
	}, disp, img)
	want := []image.Rectangle{image.Rect(3722, 2094, 3840, 2160)}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLookupWindowOnNiri(t *testing.T) {
	fakeNiri(t, map[string]any{"Windows": []any{
		map[string]any{"id": 26, "pid": os.Getpid(), "app_id": "divemakeup", "title": "Settings"},
		map[string]any{"id": 31, "pid": 1, "app_id": "firefox", "title": "Docs"},
	}})
	b := newMaskBackend()
	w, err := b.LookupWindow(context.Background(), "niri:31", []int{os.Getpid()})
	if err != nil || w.WindowID != "niri:31" || w.AppID != "firefox" || w.PID != 1 {
		t.Fatalf("lookup: %+v %v", w, err)
	}
	if _, err := b.LookupWindow(context.Background(), "niri:26", []int{os.Getpid()}); err == nil {
		t.Fatal("Dive's own windows must never be returned as targets")
	}
	if _, err := b.LookupWindow(context.Background(), "niri:99", nil); err == nil {
		t.Fatal("missing windows must fail")
	}
	if _, err := b.LookupWindow(context.Background(), "hwnd:1", nil); err == nil {
		t.Fatal("non-niri ids must fail")
	}
}
