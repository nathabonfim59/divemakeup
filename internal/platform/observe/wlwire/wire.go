//go:build linux

// Package wlwire is a minimal Wayland wire-protocol client: message framing, argument encoding,
// fd passing and roundtrips. It knows no protocol semantics; read-only capture (observe) and the
// broker-only input executor build their protocol handling on top of it.
package wlwire

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrUnavailable means there is no reachable Wayland display.
	ErrUnavailable = errors.New("wayland: no Wayland display (WAYLAND_DISPLAY unset or unreachable)")
	// ErrProtocol reports a malformed message or a wl_display.error from the compositor.
	ErrProtocol = errors.New("wayland: protocol error")
)

const (
	// DisplayID is the object id of wl_display.
	DisplayID      = 1
	maxWaylandMsg  = 4096
	waylandHdrSize = 8
)

// Message is one decoded event.
type Message struct {
	Obj    uint32
	Opcode uint16
	Args   []byte
}

// Conn is a client connection. It is not safe for concurrent use.
type Conn struct {
	c      *net.UnixConn
	nextID uint32
	buf    []byte
}

// SocketPath resolves the compositor socket from WAYLAND_DISPLAY and XDG_RUNTIME_DIR.
func SocketPath(getenv func(string) string) (string, error) {
	disp := strings.TrimSpace(getenv("WAYLAND_DISPLAY"))
	if disp == "" {
		return "", ErrUnavailable
	}
	if filepath.IsAbs(disp) {
		return disp, nil
	}
	rt := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if rt == "" {
		return "", ErrUnavailable
	}
	return filepath.Join(rt, disp), nil
}

// Dial connects to the session compositor. The ctx deadline (or 5s) bounds all I/O until
// SetDeadline changes it.
func Dial(ctx context.Context) (*Conn, error) {
	path, err := SocketPath(os.Getenv)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	uc, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return nil, ErrUnavailable
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = uc.SetDeadline(dl)
	} else {
		_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	}
	return &Conn{c: uc, nextID: 2}, nil
}

// SetDeadline bounds subsequent I/O (zero clears it).
func (w *Conn) SetDeadline(t time.Time) error { return w.c.SetDeadline(t) }

// Close closes the connection; the compositor then destroys every object it created.
func (w *Conn) Close() error { return w.c.Close() }

// NewID allocates a client object id.
func (w *Conn) NewID() uint32 {
	id := w.nextID
	w.nextID++
	return id
}

// Args builds a request payload.
type Args struct{ b []byte }

// Bytes returns the encoded payload.
func (a *Args) Bytes() []byte { return a.b }

func (a *Args) U32(v uint32) *Args {
	a.b = binary.LittleEndian.AppendUint32(a.b, v)
	return a
}

func (a *Args) I32(v int32) *Args { return a.U32(uint32(v)) }

// Fixed appends a wl_fixed_t (24.8 signed fixed point).
func (a *Args) Fixed(v float64) *Args {
	return a.I32(int32(math.Round(math.Max(math.Min(v*256, math.MaxInt32), math.MinInt32))))
}

func (a *Args) Str(s string) *Args {
	n := len(s) + 1
	a.U32(uint32(n))
	a.b = append(a.b, s...)
	a.b = append(a.b, 0)
	for len(a.b)%4 != 0 {
		a.b = append(a.b, 0)
	}
	return a
}

// Encode frames a request.
func Encode(obj uint32, opcode uint16, payload []byte) []byte {
	size := waylandHdrSize + len(payload)
	out := make([]byte, 0, size)
	out = binary.LittleEndian.AppendUint32(out, obj)
	out = binary.LittleEndian.AppendUint32(out, uint32(size)<<16|uint32(opcode))
	return append(out, payload...)
}

// Send writes one request.
func (w *Conn) Send(obj uint32, opcode uint16, a *Args) error {
	var payload []byte
	if a != nil {
		payload = a.b
	}
	_, err := w.c.Write(Encode(obj, opcode, payload))
	return err
}

// SendWithFD sends a request whose fd argument travels as SCM_RIGHTS ancillary data.
func (w *Conn) SendWithFD(obj uint32, opcode uint16, a *Args, fd int) error {
	var payload []byte
	if a != nil {
		payload = a.b
	}
	_, _, err := w.c.WriteMsgUnix(Encode(obj, opcode, payload), syscall.UnixRights(fd), nil)
	return err
}

// Read returns the next event, buffering partial reads.
func (w *Conn) Read() (Message, error) {
	for {
		if msg, rest, ok, err := Parse(w.buf); err != nil {
			return Message{}, err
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
		return Message{}, err
	}
}

// Parse decodes one message from b, reporting ok=false when b holds only part of one.
func Parse(b []byte) (Message, []byte, bool, error) {
	if len(b) < waylandHdrSize {
		return Message{}, b, false, nil
	}
	obj := binary.LittleEndian.Uint32(b[0:4])
	word := binary.LittleEndian.Uint32(b[4:8])
	size := int(word >> 16)
	if size < waylandHdrSize || size > maxWaylandMsg || size%4 != 0 {
		return Message{}, nil, false, fmt.Errorf("%w: bad message size %d", ErrProtocol, size)
	}
	if len(b) < size {
		return Message{}, b, false, nil
	}
	args := make([]byte, size-waylandHdrSize)
	copy(args, b[waylandHdrSize:size])
	return Message{Obj: obj, Opcode: uint16(word & 0xffff), Args: args}, b[size:], true, nil
}

// Reader decodes event arguments in order.
type Reader struct {
	b   []byte
	err error
}

// NewReader reads the arguments of one message.
func NewReader(b []byte) *Reader { return &Reader{b: b} }

// Err reports the first decoding error.
func (r *Reader) Err() error { return r.err }

func (r *Reader) U32() uint32 {
	if r.err != nil || len(r.b) < 4 {
		r.err = ErrProtocol
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *Reader) I32() int32 { return int32(r.U32()) }

func (r *Reader) Str() string {
	n := int(r.U32())
	if r.err != nil {
		return ""
	}
	padded := (n + 3) &^ 3
	if n == 0 {
		return ""
	}
	if len(r.b) < padded {
		r.err = ErrProtocol
		return ""
	}
	s := string(r.b[:n-1]) // drop trailing NUL
	r.b = r.b[padded:]
	return s
}

// Roundtrip sends wl_display.sync and dispatches events to handle until the callback fires.
func (w *Conn) Roundtrip(handle func(Message) error) error {
	cb := w.NewID()
	if err := w.Send(DisplayID, 0, (&Args{}).U32(cb)); err != nil {
		return err
	}
	for {
		msg, err := w.Read()
		if err != nil {
			return err
		}
		if msg.Obj == cb && msg.Opcode == 0 {
			return nil
		}
		if err := w.DispatchCommon(msg); err != nil {
			return err
		}
		if handle != nil {
			if err := handle(msg); err != nil {
				return err
			}
		}
	}
}

// DispatchCommon turns wl_display.error into an error and ignores delete_id.
func (w *Conn) DispatchCommon(msg Message) error {
	if msg.Obj != DisplayID {
		return nil
	}
	if msg.Opcode == 0 {
		r := NewReader(msg.Args)
		obj, code, text := r.U32(), r.U32(), r.Str()
		return fmt.Errorf("%w: object %d code %d: %s", ErrProtocol, obj, code, text)
	}
	return nil
}
