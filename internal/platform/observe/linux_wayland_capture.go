//go:build linux

package observe

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"sort"
	"strings"

	"github.com/web-casa/divemakeup/internal/domain"
)

var errScreencopyUnsupported = errors.New("observe: compositor has no zwlr_screencopy_manager_v1")

// waylandOutput is one wl_output as GDK sees it. Index is its position in registry order, which is
// the order GDK (and therefore MyGo's Screen.Displays IDs) uses on Wayland.
type waylandOutput struct {
	Index        int
	globalName   uint32
	objID        uint32
	Name         string // connector, e.g. "DP-7" (wl_output v4 / xdg-output v2)
	Description  string
	Make, Model  string
	X, Y         int32 // wl_output.geometry position (compositor space)
	ModeW, ModeH int32 // current mode, physical pixels, unrotated panel orientation
	Scale        int32
	Transform    WlrootsTransform
	LogicalX     int32
	LogicalY     int32
	LogicalW     int32
	LogicalH     int32
	hasLogical   bool
}

// orientedMode returns the physical pixel size in the displayed (rotated) orientation.
func (o waylandOutput) orientedMode() (int32, int32) {
	switch o.Transform {
	case WlTransform90, WlTransform270, WlTransformFlipped90, WlTransformFlipped270:
		return o.ModeH, o.ModeW
	default:
		return o.ModeW, o.ModeH
	}
}

// logicalRect returns the output's logical (DIP) rectangle, deriving it from the mode and integer
// scale when the compositor lacks xdg-output.
func (o waylandOutput) logicalRect() domain.Rect {
	if o.hasLogical && o.LogicalW > 0 && o.LogicalH > 0 {
		return domain.Rect{X: float64(o.LogicalX), Y: float64(o.LogicalY), Width: float64(o.LogicalW), Height: float64(o.LogicalH)}
	}
	w, h := o.orientedMode()
	s := o.Scale
	if s <= 0 {
		s = 1
	}
	return domain.Rect{X: float64(o.X), Y: float64(o.Y), Width: float64(w / s), Height: float64(h / s)}
}

type waylandGlobal struct {
	name    uint32
	iface   string
	version uint32
}

type waylandSession struct {
	conn        *wlConn
	outputs     []*waylandOutput
	screencopy  uint32 // zwlr_screencopy_manager_v1 object, 0 when absent
	shm         uint32
	shmFormats  map[uint32]bool
	screencopyV uint32
}

func minU32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

// openWaylandSession connects, binds outputs (+ xdg-output), wl_shm and screencopy, and waits until
// every output has reported its geometry.
func openWaylandSession(ctx context.Context) (*waylandSession, error) {
	conn, err := dialWayland(ctx)
	if err != nil {
		return nil, err
	}
	s := &waylandSession{conn: conn, shmFormats: map[uint32]bool{}}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()

	registry := conn.newID()
	if err := conn.send(wlDisplayID, 1, (&wlArgs{}).u32(registry)); err != nil {
		return nil, err
	}
	var globals []waylandGlobal
	if err := conn.roundtrip(func(m wlMessage) error {
		if m.obj == registry && m.opcode == 0 {
			r := wlReader{b: m.args}
			g := waylandGlobal{name: r.u32(), iface: r.str(), version: r.u32()}
			if r.err != nil {
				return r.err
			}
			globals = append(globals, g)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	bind := func(g waylandGlobal, version uint32) (uint32, error) {
		id := conn.newID()
		err := conn.send(registry, 0, (&wlArgs{}).u32(g.name).str(g.iface).u32(version).u32(id))
		return id, err
	}

	var xdgManager uint32
	for _, g := range globals {
		switch g.iface {
		case "wl_output":
			id, err := bind(g, minU32(g.version, 4))
			if err != nil {
				return nil, err
			}
			s.outputs = append(s.outputs, &waylandOutput{Index: len(s.outputs), globalName: g.name, objID: id, Scale: 1})
		case "zxdg_output_manager_v1":
			if xdgManager == 0 {
				if xdgManager, err = bind(g, minU32(g.version, 3)); err != nil {
					return nil, err
				}
			}
		case "zwlr_screencopy_manager_v1":
			if s.screencopy == 0 {
				s.screencopyV = minU32(g.version, 3)
				if s.screencopy, err = bind(g, s.screencopyV); err != nil {
					return nil, err
				}
			}
		case "wl_shm":
			if s.shm == 0 {
				if s.shm, err = bind(g, 1); err != nil {
					return nil, err
				}
			}
		}
	}

	xdgFor := map[uint32]*waylandOutput{}
	if xdgManager != 0 {
		for _, o := range s.outputs {
			id := conn.newID()
			if err := conn.send(xdgManager, 1, (&wlArgs{}).u32(id).u32(o.objID)); err != nil {
				return nil, err
			}
			xdgFor[id] = o
		}
	}
	byObj := map[uint32]*waylandOutput{}
	for _, o := range s.outputs {
		byObj[o.objID] = o
	}

	handle := func(m wlMessage) error {
		r := wlReader{b: m.args}
		if o, ok := byObj[m.obj]; ok {
			switch m.opcode {
			case 0: // geometry
				o.X, o.Y = r.i32(), r.i32()
				_, _, _ = r.i32(), r.i32(), r.i32() // physical mm, subpixel
				o.Make, o.Model = r.str(), r.str()
				o.Transform = WlrootsTransform(r.i32() & 7)
			case 1: // mode
				flags, w, h := r.u32(), r.i32(), r.i32()
				if flags&1 != 0 {
					o.ModeW, o.ModeH = w, h
				}
			case 3: // scale
				o.Scale = r.i32()
			case 4: // name
				o.Name = r.str()
			case 5: // description
				o.Description = r.str()
			}
			return r.err
		}
		if o, ok := xdgFor[m.obj]; ok {
			switch m.opcode {
			case 0:
				o.LogicalX, o.LogicalY = r.i32(), r.i32()
				o.hasLogical = true
			case 1:
				o.LogicalW, o.LogicalH = r.i32(), r.i32()
			case 3:
				if n := r.str(); o.Name == "" {
					o.Name = n
				}
			}
			return r.err
		}
		if m.obj == s.shm && m.opcode == 0 {
			s.shmFormats[r.u32()] = true
			return r.err
		}
		return nil
	}
	// Two roundtrips: the first delivers wl_output/xdg-output events, the second catches any late ones.
	for i := 0; i < 2; i++ {
		if err := conn.roundtrip(handle); err != nil {
			return nil, err
		}
	}
	// Keep only outputs that reported a usable mode.
	kept := s.outputs[:0]
	for _, o := range s.outputs {
		if o.ModeW > 0 && o.ModeH > 0 {
			kept = append(kept, o)
		}
	}
	s.outputs = kept
	sort.SliceStable(s.outputs, func(i, j int) bool { return s.outputs[i].Index < s.outputs[j].Index })
	ok = true
	return s, nil
}

func (s *waylandSession) Close() error { return s.conn.Close() }

// wl_shm formats (wl_shm.format enum; 0 and 1 are special-cased, the rest are DRM fourcc codes).
const (
	shmARGB8888 uint32 = 0
	shmXRGB8888 uint32 = 1
	shmABGR8888 uint32 = 0x34324241 // 'AB24'
	shmXBGR8888 uint32 = 0x34324258 // 'XB24'
)

func shmFormatSupported(f uint32) bool {
	switch f {
	case shmARGB8888, shmXRGB8888, shmABGR8888, shmXBGR8888:
		return true
	}
	return false
}

type screencopyBuffer struct {
	format, width, height, stride uint32
}

// captureOutput copies one output's pixels via zwlr_screencopy_v1 into an RGBA image in the output's
// displayed orientation (wl_output.transform and y-invert applied). The cursor is never drawn.
func (s *waylandSession) captureOutput(o *waylandOutput) (*image.RGBA, error) {
	if s.screencopy == 0 || s.shm == 0 {
		return nil, errScreencopyUnsupported
	}
	c := s.conn
	frame := c.newID()
	if err := c.send(s.screencopy, 0, (&wlArgs{}).u32(frame).i32(0).u32(o.objID)); err != nil {
		return nil, err
	}
	defer func() { _ = c.send(frame, 1, nil) }() // zwlr_screencopy_frame_v1.destroy

	var chosen *screencopyBuffer
	var flags uint32
	bufferDone := false
	for !bufferDone {
		m, err := c.read()
		if err != nil {
			return nil, err
		}
		if err := c.dispatchCommon(m); err != nil {
			return nil, err
		}
		if m.obj != frame {
			continue
		}
		r := wlReader{b: m.args}
		switch m.opcode {
		case 0: // buffer (shm)
			b := screencopyBuffer{format: r.u32(), width: r.u32(), height: r.u32(), stride: r.u32()}
			if r.err != nil {
				return nil, r.err
			}
			if chosen == nil && shmFormatSupported(b.format) {
				bb := b
				chosen = &bb
			}
			if s.screencopyV < 3 {
				bufferDone = true // v1/v2 send exactly one buffer event and expect copy right away
			}
		case 1: // flags
			flags = r.u32()
		case 3: // failed
			return nil, fmt.Errorf("observe: screencopy failed for output %s", o.Name)
		case 6: // buffer_done (v3)
			bufferDone = true
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("observe: screencopy offered no supported shm format for output %s", o.Name)
	}
	if chosen.width == 0 || chosen.height == 0 || chosen.stride < chosen.width*4 || chosen.width > 16384 || chosen.height > 16384 {
		return nil, fmt.Errorf("observe: screencopy buffer has invalid geometry %dx%d stride %d", chosen.width, chosen.height, chosen.stride)
	}
	size := int64(chosen.stride) * int64(chosen.height)

	f, err := os.CreateTemp(os.Getenv("XDG_RUNTIME_DIR"), "dive-screencopy-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name()) // anonymous: only the fd keeps it alive
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		return nil, err
	}

	pool, buffer := c.newID(), c.newID()
	if err := c.sendWithFD(s.shm, 0, (&wlArgs{}).u32(pool).i32(int32(size)), int(f.Fd())); err != nil {
		return nil, err
	}
	if err := c.send(pool, 0, (&wlArgs{}).u32(buffer).i32(0).i32(int32(chosen.width)).i32(int32(chosen.height)).i32(int32(chosen.stride)).u32(chosen.format)); err != nil {
		return nil, err
	}
	defer func() {
		_ = c.send(buffer, 0, nil) // wl_buffer.destroy
		_ = c.send(pool, 1, nil)   // wl_shm_pool.destroy
	}()
	if err := c.send(frame, 0, (&wlArgs{}).u32(buffer)); err != nil { // copy
		return nil, err
	}
	for {
		m, err := c.read()
		if err != nil {
			return nil, err
		}
		if err := c.dispatchCommon(m); err != nil {
			return nil, err
		}
		if m.obj != frame {
			continue
		}
		if m.opcode == 1 {
			r := wlReader{b: m.args}
			flags = r.u32()
		}
		if m.opcode == 3 {
			return nil, fmt.Errorf("observe: screencopy failed for output %s", o.Name)
		}
		if m.opcode == 2 { // ready
			break
		}
	}
	raw := make([]byte, size)
	if _, err := f.ReadAt(raw, 0); err != nil {
		return nil, err
	}
	img := shmToRGBA(raw, *chosen, flags&1 != 0)
	return orientImage(img, o.Transform), nil
}

// shmToRGBA converts a 32-bit wl_shm buffer into RGBA (alpha forced opaque), flipping rows when the
// compositor reports y-invert.
func shmToRGBA(raw []byte, b screencopyBuffer, yInvert bool) *image.RGBA {
	w, h, stride := int(b.width), int(b.height), int(b.stride)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	swapRB := b.format == shmARGB8888 || b.format == shmXRGB8888 // little-endian B,G,R,A in memory
	for y := 0; y < h; y++ {
		srcY := y
		if yInvert {
			srcY = h - 1 - y
		}
		src := raw[srcY*stride : srcY*stride+w*4]
		dst := out.Pix[y*out.Stride : y*out.Stride+w*4]
		for x := 0; x < w*4; x += 4 {
			if swapRB {
				dst[x], dst[x+1], dst[x+2] = src[x+2], src[x+1], src[x]
			} else {
				dst[x], dst[x+1], dst[x+2] = src[x], src[x+1], src[x+2]
			}
			dst[x+3] = 0xff
		}
	}
	return out
}

// orientImage maps a buffer-space image into the output's displayed orientation using the same
// wl_output.transform math as the overlay geometry helpers.
func orientImage(buf *image.RGBA, t WlrootsTransform) *image.RGBA {
	if t == WlTransformNormal {
		return buf
	}
	bw, bh := buf.Bounds().Dx(), buf.Bounds().Dy()
	ow, oh := bw, bh
	switch t {
	case WlTransform90, WlTransform270, WlTransformFlipped90, WlTransformFlipped270:
		ow, oh = bh, bw
	}
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := 0; y < oh; y++ {
		for x := 0; x < ow; x++ {
			p, err := TransformWlrootsOutputToBuffer(domain.Point{X: float64(x) + 0.5, Y: float64(y) + 0.5}, float64(ow), float64(oh), t)
			if err != nil {
				continue
			}
			sx, sy := int(p.X), int(p.Y)
			if sx < 0 || sy < 0 || sx >= bw || sy >= bh {
				continue
			}
			si := sy*buf.Stride + sx*4
			di := y*out.Stride + x*4
			copy(out.Pix[di:di+4], buf.Pix[si:si+4])
		}
	}
	return out
}

// outputLabel is the human-readable display name ("DP-7 LG ULTRAWIDE").
func (o waylandOutput) outputLabel() string {
	parts := []string{}
	if o.Name != "" {
		parts = append(parts, o.Name)
	}
	if m := strings.TrimSpace(o.Model); m != "" && !strings.EqualFold(m, "unknown") {
		parts = append(parts, m)
	} else if d := strings.TrimSpace(o.Description); d != "" {
		parts = append(parts, d)
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Display %d", o.Index)
	}
	return strings.Join(parts, " ")
}
