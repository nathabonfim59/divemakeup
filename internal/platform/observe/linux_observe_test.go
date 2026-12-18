//go:build linux

package observe

import (
	"encoding/binary"
	"image"
	"image/color"
	"testing"
)

func TestWaylandStringEncodingRoundTrip(t *testing.T) {
	for _, s := range []string{"", "a", "wl_output", "zwlr_screencopy_manager_v1"} {
		a := (&wlArgs{}).str(s).u32(7)
		if len(a.b)%4 != 0 {
			t.Fatalf("%q: payload not 4-aligned (%d)", s, len(a.b))
		}
		r := wlReader{b: a.b}
		if got := r.str(); got != s {
			t.Errorf("str round trip: got %q want %q", got, s)
		}
		if v := r.u32(); v != 7 || r.err != nil {
			t.Errorf("%q: trailing u32 = %d err=%v", s, v, r.err)
		}
	}
}

func TestParseWaylandMessage(t *testing.T) {
	msg := encodeWaylandMessage(5, 3, (&wlArgs{}).u32(42).b)
	two := append(append([]byte{}, msg...), msg[:6]...) // one full message + a partial one
	m, rest, ok, err := parseWaylandMessage(two)
	if err != nil || !ok || m.obj != 5 || m.opcode != 3 || binary.LittleEndian.Uint32(m.args) != 42 {
		t.Fatalf("got %+v ok=%v err=%v", m, ok, err)
	}
	if _, _, ok, err := parseWaylandMessage(rest); ok || err != nil {
		t.Fatalf("partial message should wait for more bytes: ok=%v err=%v", ok, err)
	}
	bad := encodeWaylandMessage(1, 0, nil)
	binary.LittleEndian.PutUint32(bad[4:], 3<<16) // size 3: invalid
	if _, _, _, err := parseWaylandMessage(bad); err == nil {
		t.Fatal("invalid size must be rejected")
	}
}

func TestShmToRGBAFormatsAndYInvert(t *testing.T) {
	// 1x2 image: top pixel R=10 G=20 B=30, bottom R=40 G=50 B=60.
	bgra := []byte{30, 20, 10, 0, 60, 50, 40, 0}
	rgba := []byte{10, 20, 30, 0, 40, 50, 60, 0}
	for _, tc := range []struct {
		name   string
		raw    []byte
		format uint32
		invert bool
		top    color.RGBA
	}{
		{"xrgb", bgra, shmXRGB8888, false, color.RGBA{10, 20, 30, 255}},
		{"argb", bgra, shmARGB8888, false, color.RGBA{10, 20, 30, 255}},
		{"xbgr", rgba, shmXBGR8888, false, color.RGBA{10, 20, 30, 255}},
		{"abgr-inverted", rgba, shmABGR8888, true, color.RGBA{40, 50, 60, 255}},
	} {
		img := shmToRGBA(tc.raw, screencopyBuffer{format: tc.format, width: 1, height: 2, stride: 4}, tc.invert)
		if got := img.RGBAAt(0, 0); got != tc.top {
			t.Errorf("%s: top pixel %v want %v", tc.name, got, tc.top)
		}
	}
}

func TestOrientImageRotations(t *testing.T) {
	// 3x2 buffer with a marked top-left pixel.
	buf := image.NewRGBA(image.Rect(0, 0, 3, 2))
	buf.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255})
	for _, tc := range []struct {
		t          WlrootsTransform
		w, h       int
		markX, mkY int
	}{
		{WlTransformNormal, 3, 2, 0, 0},
		{WlTransform90, 2, 3, 0, 2},
		{WlTransform180, 3, 2, 2, 1},
		{WlTransform270, 2, 3, 1, 0},
	} {
		out := orientImage(buf, tc.t)
		if out.Bounds().Dx() != tc.w || out.Bounds().Dy() != tc.h {
			t.Errorf("transform %d: size %v want %dx%d", tc.t, out.Bounds(), tc.w, tc.h)
			continue
		}
		if out.RGBAAt(tc.markX, tc.mkY).R != 255 {
			t.Errorf("transform %d: marker not at (%d,%d)", tc.t, tc.markX, tc.mkY)
		}
	}
}

func TestCropPortalScreenshotUnionAtMaxScale(t *testing.T) {
	// niri: two outputs side by side, union rendered at scale 2.
	left := &waylandOutput{Index: 0, ModeW: 2000, ModeH: 1000, hasLogical: true, LogicalX: 0, LogicalY: 0, LogicalW: 1000, LogicalH: 500}
	right := &waylandOutput{Index: 1, ModeW: 800, ModeH: 600, hasLogical: true, LogicalX: 1000, LogicalY: 0, LogicalW: 800, LogicalH: 600}
	img := image.NewRGBA(image.Rect(0, 0, 3600, 1200))
	img.SetRGBA(2000, 0, color.RGBA{0, 255, 0, 255}) // first pixel of the right output
	out, err := cropPortalScreenshot(img, []*waylandOutput{left, right})
	if err != nil {
		t.Fatal(err)
	}
	if b := out[0].Bounds(); b.Dx() != 2000 || b.Dy() != 1000 {
		t.Errorf("left crop %v", b)
	}
	if b := out[1].Bounds(); b.Dx() != 1600 || b.Dy() != 1200 {
		t.Errorf("right crop %v", b)
	}
	if out[1].RGBAAt(0, 0).G != 255 {
		t.Error("right crop does not start at the right output's origin")
	}
}

func TestCropPortalScreenshotSingleOutputAndMismatch(t *testing.T) {
	a := &waylandOutput{Index: 0, ModeW: 1920, ModeH: 1080, hasLogical: true, LogicalW: 1920, LogicalH: 1080}
	b := &waylandOutput{Index: 1, ModeW: 2560, ModeH: 1440, hasLogical: true, LogicalX: 1920, LogicalW: 2560, LogicalH: 1440}
	out, err := cropPortalScreenshot(image.NewRGBA(image.Rect(0, 0, 2560, 1440)), []*waylandOutput{a, b})
	if err != nil || out[1] == nil || out[0] != nil {
		t.Fatalf("single-output screenshot should map to output 1: %v %v", out, err)
	}
	if _, err := cropPortalScreenshot(image.NewRGBA(image.Rect(0, 0, 123, 77)), []*waylandOutput{a, b}); err == nil {
		t.Fatal("unrelated size must be rejected")
	}
}

func TestAppIDFromCgroup(t *testing.T) {
	cases := map[string]string{
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-niri-vicinae-2337.scope":                  "vicinae",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-gnome-org.gnome.Terminal-4242.scope":      "org.gnome.Terminal",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-divemakeup@a1b2c3.service":                "divemakeup",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-niri-divemakeup-99.scope":                 "divemakeup",
		"0::/user.slice/user-1000.slice/session-2.scope":                                                          "",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-flatpak-com.example.App\\x2dbeta-1.scope": "com.example.App-beta",
	}
	for in, want := range cases {
		if got := appIDFromCgroup(in); got != want {
			t.Errorf("appIDFromCgroup(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseProcStartTicks(t *testing.T) {
	stat := "1234 (my (weird) proc) S 1 1234 1234 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 98765 1000 100"
	if v, ok := parseProcStartTicks(stat); !ok || v != 98765 {
		t.Fatalf("got %d %v", v, ok)
	}
	if _, ok := parseProcStartTicks("garbage"); ok {
		t.Fatal("garbage must not parse")
	}
}

func TestDecodeNiriReply(t *testing.T) {
	var w *niriWindow
	if err := decodeNiriReply([]byte(`{"Ok":{"FocusedWindow":{"id":26,"title":"T","app_id":"tty59","pid":42,"is_focused":true}}}`), "FocusedWindow", &w); err != nil || w == nil || w.ID != 26 || w.PID != 42 {
		t.Fatalf("got %+v %v", w, err)
	}
	w = nil
	if err := decodeNiriReply([]byte(`{"Ok":{"FocusedWindow":null}}`), "FocusedWindow", &w); err != nil || w != nil {
		t.Fatalf("null window: %+v %v", w, err)
	}
	if err := decodeNiriReply([]byte(`{"Err":"nope"}`), "FocusedWindow", &w); err == nil {
		t.Fatal("Err reply must fail")
	}
	if id := (niriWindow{ID: 7, PID: -1}).identity().WindowID; id != "niri:7" {
		t.Fatalf("window id %q", id)
	}
}

func TestDisplayInfoForOutputMatchesGDKGeometry(t *testing.T) {
	o := &waylandOutput{Index: 2, Name: "DP-7", Model: "LG ULTRAWIDE", ModeW: 3440, ModeH: 1440, Scale: 1,
		hasLogical: true, LogicalX: 1536, LogicalY: -26, LogicalW: 3440, LogicalH: 1440}
	d := displayInfoForOutput(o)
	if d.ID != "2" || d.Name != "DP-7 LG ULTRAWIDE" || d.IsPrimary {
		t.Fatalf("unexpected identity %+v", d)
	}
	if d.LogicalBounds.X != 1536 || d.LogicalBounds.Y != -26 || d.ScaleFactor != 1 || d.PhysicalBounds.Width != 3440 {
		t.Fatalf("unexpected geometry %+v", d)
	}
	rot := &waylandOutput{Index: 0, ModeW: 1920, ModeH: 1080, Transform: WlTransform90, hasLogical: true, LogicalW: 720, LogicalH: 1280}
	if d := displayInfoForOutput(rot); d.PhysicalBounds.Width != 1080 || d.PhysicalBounds.Height != 1920 || d.ScaleFactor != 1.5 {
		t.Fatalf("rotated output geometry %+v", d)
	}
}
