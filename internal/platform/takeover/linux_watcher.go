//go:build linux

package takeover

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Linux takeover runner: watches the kernel's evdev devices (/dev/input/event*) for the user's own
// keyboard, mouse, touchpad and touchscreen activity.
//
// Synthetic input from Dive's executor goes through Wayland virtual devices inside the compositor
// and never appears in evdev, so every event seen here is physical. Devices are only read, never
// grabbed: the user's input keeps flowing normally. Key codes are not kept or forwarded; events
// are reduced to "Escape", "a key", "a click", "pointer motion" and "wheel".
//
// Reading evdev needs membership of the `input` group (or an equivalent ACL).

const (
	evKey = 0x01
	evRel = 0x02
	evAbs = 0x03

	keyEsc          = 1
	btnMouseFirst   = 0x110
	btnMouseLast    = 0x117
	btnToolFirst    = 0x140 // BTN_TOOL_PEN .. BTN_TOOL_QUADTAP, BTN_TOUCH: a finger or pen landing
	btnToolLast     = 0x14f
	relX            = 0x00
	relY            = 0x01
	relHWheel       = 0x06
	relWheel        = 0x08
	relWheelHiRes   = 0x0b
	relHWheelHiRes  = 0x0c
	inputEventSize  = 24 // struct input_event on 64-bit kernels (amd64, arm64)
	linuxHeartbeat  = 200 * time.Millisecond
	linuxRescan     = 2 * time.Second
	motionCoalesce  = 25 * time.Millisecond
	evdevReadBuffer = 64 * inputEventSize
)

type evdevKind uint8

const (
	evdevIgnore evdevKind = iota
	evdevKeyboard
	evdevPointer
	evdevBoth
)

func (k evdevKind) keyboard() bool { return k == evdevKeyboard || k == evdevBoth }
func (k evdevKind) pointer() bool  { return k == evdevPointer || k == evdevBoth }

type linuxRunner struct {
	inputDir string // /dev/input
	sysDir   string // /sys/class/input
	udevDir  string // /run/udev/data
	now      func() time.Time
}

func newNativeRunner() nativeRunner {
	return linuxRunner{inputDir: "/dev/input", sysDir: "/sys/class/input", udevDir: "/run/udev/data", now: time.Now}
}

// classifyEvdev decides whether a device is a keyboard and/or pointing device, preferring udev's
// input_id properties and falling back to the kernel capability bitmaps.
func classifyEvdev(udev map[string]string, keyCaps, relCaps, absCaps []uint64) evdevKind {
	if len(udev) > 0 && udev["ID_INPUT"] == "1" {
		if udev["ID_INPUT_ACCELEROMETER"] == "1" || udev["ID_INPUT_SWITCH"] == "1" {
			return evdevIgnore
		}
		kb := udev["ID_INPUT_KEYBOARD"] == "1"
		ptr := false
		for _, p := range []string{"ID_INPUT_MOUSE", "ID_INPUT_TOUCHPAD", "ID_INPUT_POINTINGSTICK", "ID_INPUT_TRACKBALL", "ID_INPUT_TABLET", "ID_INPUT_TOUCHSCREEN"} {
			ptr = ptr || udev[p] == "1"
		}
		return kindOf(kb, ptr)
	}
	kb := bitSet(keyCaps, keyEsc) && bitSet(keyCaps, 30 /* KEY_A */) && bitSet(keyCaps, 44 /* KEY_Z */)
	ptr := (bitSet(relCaps, relX) && bitSet(relCaps, relY)) ||
		(bitSet(absCaps, 0) && bitSet(absCaps, 1) && (bitSet(keyCaps, btnMouseFirst) || bitSet(keyCaps, 0x14a /* BTN_TOUCH */)))
	return kindOf(kb, ptr)
}

func kindOf(kb, ptr bool) evdevKind {
	switch {
	case kb && ptr:
		return evdevBoth
	case kb:
		return evdevKeyboard
	case ptr:
		return evdevPointer
	}
	return evdevIgnore
}

func bitSet(words []uint64, bit int) bool {
	i := bit / 64
	return i < len(words) && words[i]&(1<<(bit%64)) != 0
}

// parseCapBitmap reads a sysfs capability bitmap: hex words, most significant first.
func parseCapBitmap(s string) []uint64 {
	fields := strings.Fields(s)
	out := make([]uint64, len(fields))
	for i, f := range fields {
		var v uint64
		_, _ = fmt.Sscanf(f, "%x", &v)
		out[len(fields)-1-i] = v
	}
	return out
}

func parseUdevData(b []byte) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if kv, ok := strings.CutPrefix(line, "E:"); ok {
			if k, v, ok := strings.Cut(kv, "="); ok {
				props[k] = v
			}
		}
	}
	return props
}

func (r linuxRunner) classify(name string) evdevKind {
	sys := filepath.Join(r.sysDir, name)
	var udev map[string]string
	if dev, err := os.ReadFile(filepath.Join(sys, "dev")); err == nil {
		if b, err := os.ReadFile(filepath.Join(r.udevDir, "c"+strings.TrimSpace(string(dev)))); err == nil {
			udev = parseUdevData(b)
		}
	}
	read := func(n string) []uint64 {
		b, _ := os.ReadFile(filepath.Join(sys, "device", "capabilities", n))
		return parseCapBitmap(string(b))
	}
	return classifyEvdev(udev, read("key"), read("rel"), read("abs"))
}

// evdevTranslator turns raw evdev events of one device into watcher events, coalescing motion.
type evdevTranslator struct {
	kind       evdevKind
	lastMotion time.Time
	lastWheel  time.Time
}

func (t *evdevTranslator) translate(now time.Time, typ, code uint16, value int32, emit func(rawInputEvent)) {
	switch typ {
	case evKey:
		switch {
		case code == keyEsc:
			switch value {
			case 1:
				emit(rawInputEvent{kind: rawEscapeDown, detail: "linux Esc key"})
			case 2:
				emit(rawInputEvent{kind: rawEscapeDown, isRepeat: true, detail: "linux Esc key repeat"})
			case 0:
				emit(rawInputEvent{kind: rawEscapeUp})
			}
		case value != 1:
			// Releases and auto-repeat add nothing: the press already signalled takeover.
		case code >= btnMouseFirst && code <= btnMouseLast:
			emit(rawInputEvent{kind: rawMouseClick, pointUnknown: true, detail: "linux physical mouse button"})
		case code >= btnToolFirst && code <= btnToolLast:
			t.motion(now, emit)
		default:
			emit(rawInputEvent{kind: rawKeyDown, detail: "linux physical key"})
		}
	case evRel:
		switch code {
		case relX, relY:
			t.motion(now, emit)
		case relWheel, relHWheel, relWheelHiRes, relHWheelHiRes:
			if now.Sub(t.lastWheel) >= motionCoalesce {
				t.lastWheel = now
				emit(rawInputEvent{kind: rawMouseWheel, detail: "linux physical scroll wheel"})
			}
		}
	case evAbs:
		if t.kind.pointer() {
			t.motion(now, emit)
		}
	}
}

func (t *evdevTranslator) motion(now time.Time, emit func(rawInputEvent)) {
	if now.Sub(t.lastMotion) >= motionCoalesce {
		t.lastMotion = now
		emit(rawInputEvent{kind: rawPointerMove, detail: "linux physical pointer movement"})
	}
}

type evdevDevice struct {
	kind evdevKind
	// virtual marks uinput devices (ydotool, snippet expanders, remapping daemons). Their input
	// still signals takeover, but they do not count as the user's keyboard or pointer for health.
	virtual bool
	f       *os.File
}

// isVirtualDevice reports whether the device sits under /devices/virtual (uinput) in sysfs.
func (r linuxRunner) isVirtualDevice(name string) bool {
	p, err := filepath.EvalSymlinks(filepath.Join(r.sysDir, name, "device"))
	if err != nil {
		return true
	}
	return strings.Contains(p, "/devices/virtual/")
}

func (r linuxRunner) Run(ctx context.Context, emit func(rawInputEvent), report func(monitorStatus)) error {
	var mu sync.Mutex
	devices := map[string]*evdevDevice{}
	gone := make(chan string, 16)
	var readers sync.WaitGroup
	defer func() {
		mu.Lock()
		for _, d := range devices {
			_ = d.f.Close()
		}
		mu.Unlock()
		readers.Wait()
	}()

	scan := func() (denied []string, err error) {
		entries, err := os.ReadDir(r.inputDir)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "event") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			mu.Lock()
			_, open := devices[name]
			mu.Unlock()
			if open {
				continue
			}
			kind := r.classify(name)
			if kind == evdevIgnore {
				continue
			}
			f, err := os.OpenFile(filepath.Join(r.inputDir, name), os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err != nil {
				if errors.Is(err, fs.ErrPermission) {
					denied = append(denied, name)
				}
				continue
			}
			d := &evdevDevice{kind: kind, virtual: r.isVirtualDevice(name), f: f}
			mu.Lock()
			devices[name] = d
			mu.Unlock()
			readers.Add(1)
			go func() {
				defer readers.Done()
				r.read(ctx, d, emit)
				select {
				case gone <- name:
				case <-ctx.Done():
				}
			}()
		}
		return denied, nil
	}

	status := func() monitorStatus {
		mu.Lock()
		defer mu.Unlock()
		st := monitorStatus{LoopAlive: true}
		for _, d := range devices {
			if d.virtual {
				continue
			}
			st.KeyboardMonitorValid = st.KeyboardMonitorValid || d.kind.keyboard()
			st.PointerMonitorValid = st.PointerMonitorValid || d.kind.pointer()
		}
		return st
	}

	denied, err := scan()
	if err != nil {
		report(monitorStatus{FaultReason: "linux takeover: cannot list input devices"})
		return fmt.Errorf("linux takeover: %w", err)
	}
	if st := status(); !st.KeyboardMonitorValid || !st.PointerMonitorValid {
		reason := "linux takeover: no readable keyboard and pointing device"
		if len(denied) > 0 {
			reason = "linux takeover: permission denied reading /dev/input (add your user to the 'input' group and log in again)"
		}
		report(monitorStatus{LoopAlive: true, KeyboardMonitorValid: st.KeyboardMonitorValid, PointerMonitorValid: st.PointerMonitorValid, FaultReason: reason})
		if len(denied) > 0 {
			return fmt.Errorf("%w: %s", ErrTapPermissionDenied, reason)
		}
		return fmt.Errorf("%w: %s", ErrTakeoverUnsupported, reason)
	}
	report(status())

	beat := time.NewTicker(linuxHeartbeat)
	defer beat.Stop()
	rescan := time.NewTicker(linuxRescan)
	defer rescan.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case name := <-gone:
			mu.Lock()
			if d, ok := devices[name]; ok {
				_ = d.f.Close()
				delete(devices, name)
			}
			mu.Unlock()
		case <-rescan.C:
			if _, err := scan(); err != nil {
				report(monitorStatus{FaultReason: "linux takeover: input device rescan failed"})
				return fmt.Errorf("linux takeover: %w", err)
			}
		case <-beat.C:
			st := status()
			if !st.KeyboardMonitorValid || !st.PointerMonitorValid {
				st.FaultReason = "linux takeover: keyboard or pointing device disappeared"
				report(st)
				return errors.New(st.FaultReason)
			}
			report(st)
		}
	}
}

// read forwards one device's events until it is closed or removed.
func (r linuxRunner) read(ctx context.Context, d *evdevDevice, emit func(rawInputEvent)) {
	t := &evdevTranslator{kind: d.kind}
	buf := make([]byte, evdevReadBuffer)
	var pending []byte
	for ctx.Err() == nil {
		n, err := d.f.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			now := r.now()
			for len(pending) >= inputEventSize {
				ev := pending[:inputEventSize]
				typ := binary.LittleEndian.Uint16(ev[16:18])
				code := binary.LittleEndian.Uint16(ev[18:20])
				value := int32(binary.LittleEndian.Uint32(ev[20:24]))
				t.translate(now, typ, code, value, emit)
				pending = pending[inputEventSize:]
			}
		}
		if err != nil {
			return
		}
	}
}
