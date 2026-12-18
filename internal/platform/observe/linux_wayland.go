//go:build linux

package observe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A minimal, read-only Wayland wire-protocol client: just enough to list outputs (wl_output +
// zxdg_output_v1) and copy their pixels with zwlr_screencopy_v1. It never creates surfaces, never
// takes input or focus, and never touches the clipboard.

var (
	errWaylandUnavailable = errors.New("observe: no Wayland display (WAYLAND_DISPLAY unset or unreachable)")
	errWaylandProtocol    = errors.New("observe: Wayland protocol error")
)

const (
	wlDisplayID    = 1
	maxWaylandMsg  = 4096
	waylandHdrSize = 8
)

type wlMessage struct {
	obj    uint32
	opcode uint16
	args   []byte
}

type wlConn struct {
	c      *net.UnixConn
	nextID uint32
	buf    []byte
}

func waylandSocketPath(getenv func(string) string) (string, error) {
	disp := strings.TrimSpace(getenv("WAYLAND_DISPLAY"))
	if disp == "" {
		return "", errWaylandUnavailable
	}
	if filepath.IsAbs(disp) {
		return disp, nil
	}
	rt := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if rt == "" {
		return "", errWaylandUnavailable
	}
	return filepath.Join(rt, disp), nil
}

func dialWayland(ctx context.Context) (*wlConn, error) {
	path, err := waylandSocketPath(os.Getenv)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errWaylandUnavailable, err)
	}
	uc, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return nil, errWaylandUnavailable
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = uc.SetDeadline(dl)
	} else {
		_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	}
	return &wlConn{c: uc, nextID: 2}, nil
}

func (w *wlConn) Close() error { return w.c.Close() }

func (w *wlConn) newID() uint32 {
	id := w.nextID
	w.nextID++
	return id
}

// wlArgs builds a Wayland argument payload.
type wlArgs struct{ b []byte }

func (a *wlArgs) u32(v uint32) *wlArgs {
	a.b = binary.LittleEndian.AppendUint32(a.b, v)
	return a
}

func (a *wlArgs) i32(v int32) *wlArgs { return a.u32(uint32(v)) }

func (a *wlArgs) str(s string) *wlArgs {
	n := len(s) + 1
	a.u32(uint32(n))
	a.b = append(a.b, s...)
	a.b = append(a.b, 0)
	for len(a.b)%4 != 0 {
		a.b = append(a.b, 0)
	}
	return a
}

func encodeWaylandMessage(obj uint32, opcode uint16, payload []byte) []byte {
	size := waylandHdrSize + len(payload)
	out := make([]byte, 0, size)
	out = binary.LittleEndian.AppendUint32(out, obj)
	out = binary.LittleEndian.AppendUint32(out, uint32(size)<<16|uint32(opcode))
	return append(out, payload...)
}

func (w *wlConn) send(obj uint32, opcode uint16, a *wlArgs) error {
	var payload []byte
	if a != nil {
		payload = a.b
	}
	_, err := w.c.Write(encodeWaylandMessage(obj, opcode, payload))
	return err
}

// sendWithFD sends a request whose fd argument travels as SCM_RIGHTS ancillary data.
func (w *wlConn) sendWithFD(obj uint32, opcode uint16, a *wlArgs, fd int) error {
	var payload []byte
	if a != nil {
		payload = a.b
	}
	_, _, err := w.c.WriteMsgUnix(encodeWaylandMessage(obj, opcode, payload), syscall.UnixRights(fd), nil)
	return err
}

// read returns the next event, buffering partial reads.
func (w *wlConn) read() (wlMessage, error) {
	for {
		if msg, rest, ok, err := parseWaylandMessage(w.buf); err != nil {
			return wlMessage{}, err
		} else if ok {
			w.buf = rest
			return msg, nil
		}
		chunk := make([]byte, maxWaylandMsg)
		n, err := w.c.Read(chunk)
		if n > 0 {
			w.buf = append(w.buf, chunk[:n]...)
			continue
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return wlMessage{}, err
	}
}

func parseWaylandMessage(b []byte) (wlMessage, []byte, bool, error) {
	if len(b) < waylandHdrSize {
		return wlMessage{}, b, false, nil
	}
	obj := binary.LittleEndian.Uint32(b[0:4])
	word := binary.LittleEndian.Uint32(b[4:8])
	size := int(word >> 16)
	if size < waylandHdrSize || size > maxWaylandMsg || size%4 != 0 {
		return wlMessage{}, nil, false, fmt.Errorf("%w: bad message size %d", errWaylandProtocol, size)
	}
	if len(b) < size {
		return wlMessage{}, b, false, nil
	}
	args := make([]byte, size-waylandHdrSize)
	copy(args, b[waylandHdrSize:size])
	return wlMessage{obj: obj, opcode: uint16(word & 0xffff), args: args}, b[size:], true, nil
}

// wlReader decodes event arguments in order.
type wlReader struct {
	b   []byte
	err error
}

func (r *wlReader) u32() uint32 {
	if r.err != nil || len(r.b) < 4 {
		r.err = errWaylandProtocol
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *wlReader) i32() int32 { return int32(r.u32()) }

func (r *wlReader) str() string {
	n := int(r.u32())
	if r.err != nil {
		return ""
	}
	padded := (n + 3) &^ 3
	if n == 0 {
		return ""
	}
	if len(r.b) < padded {
		r.err = errWaylandProtocol
		return ""
	}
	s := string(r.b[:n-1]) // drop trailing NUL
	r.b = r.b[padded:]
	return s
}

// roundtrip sends wl_display.sync and dispatches events to handle until the callback fires.
func (w *wlConn) roundtrip(handle func(wlMessage) error) error {
	cb := w.newID()
	if err := w.send(wlDisplayID, 0, (&wlArgs{}).u32(cb)); err != nil {
		return err
	}
	for {
		msg, err := w.read()
		if err != nil {
			return err
		}
		if msg.obj == cb && msg.opcode == 0 {
			return nil
		}
		if err := w.dispatchCommon(msg); err != nil {
			return err
		}
		if handle != nil {
			if err := handle(msg); err != nil {
				return err
			}
		}
	}
}

// dispatchCommon turns wl_display.error into an error and ignores delete_id.
func (w *wlConn) dispatchCommon(msg wlMessage) error {
	if msg.obj != wlDisplayID {
		return nil
	}
	if msg.opcode == 0 {
		r := wlReader{b: msg.args}
		obj, code, text := r.u32(), r.u32(), r.str()
		return fmt.Errorf("%w: object %d code %d: %s", errWaylandProtocol, obj, code, text)
	}
	return nil
}
