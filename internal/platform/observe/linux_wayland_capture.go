//go:build linux

package observe

import (
	"github.com/web-casa/divemakeup/internal/platform/observe/wlwire"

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

	registry := conn.NewID()
	if err := conn.Send(wlDisplayID, 1, (&wlArgs{}).U32(registry)); err != nil {
		return nil, err
	}
	var globals []waylandGlobal
	if err := conn.Roundtrip(func(m wlMessage) error {
		if m.Obj == registry && m.Opcode == 0 {
			r := wlwire.NewReader(m.Args)
			g := waylandGlobal{name: r.U32(), iface: r.Str(), version: r.U32()}
			if r.Err() != nil {
				return r.Err()
			}
			globals = append(globals, g)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	bind := func(g waylandGlobal, version uint32) (uint32, error) {
		id := conn.NewID()
		err := conn.Send(registry, 0, (&wlArgs{}).U32(g.name).Str(g.iface).U32(version).U32(id))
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
			id := conn.NewID()
			if err := conn.Send(xdgManager, 1, (&wlArgs{}).U32(id).U32(o.objID)); err != nil {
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
		r := wlwire.NewReader(m.Args)
		if o, ok := byObj[m.Obj]; ok {
			switch m.Opcode {
			case 0: // geometry
				o.X, o.Y = r.I32(), r.I32()
				_, _, _ = r.I32(), r.I32(), r.I32() // physical mm, subpixel
				o.Make, o.Model = r.Str(), r.Str()
				o.Transform = WlrootsTransform(r.I32() & 7)
			case 1: // mode
				flags, w, h := r.U32(), r.I32(), r.I32()
				if flags&1 != 0 {
					o.ModeW, o.ModeH = w, h
				}
			case 3: // scale
				o.Scale = r.I32()
			case 4: // name
				o.Name = r.Str()
			case 5: // description
				o.Description = r.Str()
			}
			return r.Err()
		}
		if o, ok := xdgFor[m.Obj]; ok {
			switch m.Opcode {
			case 0:
				o.LogicalX, o.LogicalY = r.I32(), r.I32()
				o.hasLogical = true
			case 1:
				o.LogicalW, o.LogicalH = r.I32(), r.I32()
			case 3:
				if n := r.Str(); o.Name == "" {
					o.Name = n
				}
			}
			return r.Err()
		}
		if m.Obj == s.shm && m.Opcode == 0 {
			s.shmFormats[r.U32()] = true
			return r.Err()
		}
		return nil
	}
	// Two roundtrips: the first delivers wl_output/xdg-output events, the second catches any late ones.
	for i := 0; i < 2; i++ {
		if err := conn.Roundtrip(handle); err != nil {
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
	frame := c.NewID()
	if err := c.Send(s.screencopy, 0, (&wlArgs{}).U32(frame).I32(0).U32(o.objID)); err != nil {
		return nil, err
	}
	defer func() { _ = c.Send(frame, 1, nil) }() // zwlr_screencopy_frame_v1.destroy

	var chosen *screencopyBuffer
	var flags uint32
	bufferDone := false
	for !bufferDone {
		m, err := c.Read()
		if err != nil {
			return nil, err
		}
		if err := c.DispatchCommon(m); err != nil {
			return nil, err
		}
		if m.Obj != frame {
			continue
		}
		r := wlwire.NewReader(m.Args)
		switch m.Opcode {
		case 0: // buffer (shm)
			b := screencopyBuffer{format: r.U32(), width: r.U32(), height: r.U32(), stride: r.U32()}
			if r.Err() != nil {
				return nil, r.Err()
			}
			if chosen == nil && shmFormatSupported(b.format) {
				bb := b
				chosen = &bb
			}
			if s.screencopyV < 3 {
				bufferDone = true // v1/v2 send exactly one buffer event and expect copy right away
			}
		case 1: // flags
			flags = r.U32()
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

	pool, buffer := c.NewID(), c.NewID()
	if err := c.SendWithFD(s.shm, 0, (&wlArgs{}).U32(pool).I32(int32(size)), int(f.Fd())); err != nil {
		return nil, err
	}
	if err := c.Send(pool, 0, (&wlArgs{}).U32(buffer).I32(0).I32(int32(chosen.width)).I32(int32(chosen.height)).I32(int32(chosen.stride)).U32(chosen.format)); err != nil {
		return nil, err
	}
	defer func() {
		_ = c.Send(buffer, 0, nil) // wl_buffer.destroy
		_ = c.Send(pool, 1, nil)   // wl_shm_pool.destroy
	}()
	if err := c.Send(frame, 0, (&wlArgs{}).U32(buffer)); err != nil { // copy
		return nil, err
	}
	for {
		m, err := c.Read()
		if err != nil {
			return nil, err
		}
		if err := c.DispatchCommon(m); err != nil {
			return nil, err
		}
		if m.Obj != frame {
			continue
		}
		if m.Opcode == 1 {
			r := wlwire.NewReader(m.Args)
			flags = r.U32()
		}
		if m.Opcode == 3 {
			return nil, fmt.Errorf("observe: screencopy failed for output %s", o.Name)
		}
		if m.Opcode == 2 { // ready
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
