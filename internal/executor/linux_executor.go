//go:build linux

package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/web-casa/divemakeup/internal/broker"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/platform/observe/wlwire"
)

// Linux input executor for Wayland compositors that offer the wlroots virtual input protocols
// (niri, sway, Hyprland, river, ...):
//   - pointer: zwlr_virtual_pointer_v1, one device per output (v2 create_virtual_pointer_with_output)
//     so absolute positions are output-relative desktop logical coordinates, the same space the
//     Linux observer reports;
//   - keyboard: zwp_virtual_keyboard_v1 with Dive's own XKB keymap (linux_keymap.go);
//   - focus_window: niri IPC, verified against the broker-authoritative target PID.
//
// Synthetic Wayland input never passes through evdev, so the evdev takeover watcher only ever
// sees the user's own hands.

var (
	// ErrWaylandInputUnavailable means the compositor lacks the virtual input protocols.
	ErrWaylandInputUnavailable = errors.New("executor: Wayland compositor offers no virtual pointer/keyboard (zwlr_virtual_pointer_manager_v1, zwp_virtual_keyboard_manager_v1)")
	errPointOffscreen          = errors.New("executor: target point is not on any output")
)

const (
	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112

	vpMotionAbsolute = 1
	vpButton         = 2
	vpAxis           = 3
	vpFrame          = 4
	vpAxisSource     = 5
	vpAxisDiscrete   = 7

	vkKeymap    = 0
	vkKey       = 1
	vkModifiers = 2

	xkbKeymapFormatV1 = 1
	axisVertical      = 0
	axisHorizontal    = 1
	axisSourceWheel   = 0
	scrollStepValue   = 15.0 // logical scroll distance per wheel detent, as libinput reports it

	textKeyDelay = 2 * time.Millisecond
)

type wlOutput struct {
	global  uint32
	obj     uint32
	xdg     uint32
	name    string
	x, y    int32
	w, h    int32
	logical bool
	pointer uint32 // virtual pointer bound to this output, created lazily
}

func (o *wlOutput) contains(p domain.Point) bool {
	return o.logical && o.w > 0 && o.h > 0 &&
		p.X >= float64(o.x) && p.X < float64(o.x+o.w) && p.Y >= float64(o.y) && p.Y < float64(o.y+o.h)
}

type linuxExecutor struct {
	opts Options
	mu   sync.Mutex

	conn       *wlwire.Conn
	registry   uint32
	seat       uint32
	vpManager  uint32
	vpVersion  uint32
	vkManager  uint32
	xdgManager uint32
	outputs    map[uint32]*wlOutput // by registry global name
	anyPointer uint32               // v1 fallback: one pointer over the whole layout
	keyboard   uint32
	keymapText string
	mods       uint32
	start      time.Time

	cursor    domain.Point
	hasCursor bool
}

func newNativeExecutor(opts Options) broker.Executor {
	return &linuxExecutor{opts: opts, start: time.Now()}
}

func (e *linuxExecutor) setAutomation(active bool) {
	if e.opts.OnAutomationState != nil {
		e.opts.OnAutomationState(active)
	}
}

func (e *linuxExecutor) now() uint32 { return uint32(time.Since(e.start).Milliseconds()) }

// session returns a live connection with the virtual devices ready, reconnecting after errors.
func (e *linuxExecutor) session(ctx context.Context) error {
	if e.conn != nil {
		_ = e.conn.SetDeadline(time.Now().Add(3 * time.Second))
		if err := e.conn.Roundtrip(e.handleEvent); err == nil {
			return nil
		}
		e.reset()
	}
	c, err := wlwire.Dial(ctx)
	if err != nil {
		return err
	}
	e.conn = c
	e.outputs = map[uint32]*wlOutput{}
	e.registry = c.NewID()
	if err := c.Send(wlwire.DisplayID, 1, (&wlwire.Args{}).U32(e.registry)); err != nil {
		e.reset()
		return err
	}
	// First roundtrip binds globals, the second collects output geometry.
	for i := 0; i < 2; i++ {
		if err := c.Roundtrip(e.handleEvent); err != nil {
			e.reset()
			return err
		}
	}
	if e.seat == 0 || e.vpManager == 0 || e.vkManager == 0 {
		e.reset()
		return ErrWaylandInputUnavailable
	}
	if err := e.ensureKeyboard(); err != nil {
		e.reset()
		return err
	}
	return c.Roundtrip(e.handleEvent)
}

func (e *linuxExecutor) reset() {
	if e.conn != nil {
		_ = e.conn.Close()
	}
	// Field by field: e.mu is held by the caller and must survive.
	e.conn, e.registry, e.seat = nil, 0, 0
	e.vpManager, e.vpVersion, e.vkManager, e.xdgManager = 0, 0, 0, 0
	e.outputs, e.anyPointer, e.keyboard, e.keymapText, e.mods = nil, 0, 0, "", 0
}

func (e *linuxExecutor) bind(name uint32, iface string, version uint32) (uint32, error) {
	id := e.conn.NewID()
	return id, e.conn.Send(e.registry, 0, (&wlwire.Args{}).U32(name).Str(iface).U32(version).U32(id))
}

func (e *linuxExecutor) handleEvent(m wlwire.Message) error {
	switch {
	case m.Obj == e.registry && m.Opcode == 0: // global
		r := wlwire.NewReader(m.Args)
		name, iface, version := r.U32(), r.Str(), r.U32()
		if r.Err() != nil {
			return r.Err()
		}
		var err error
		switch iface {
		case "wl_seat":
			if e.seat == 0 {
				e.seat, err = e.bind(name, iface, 1)
			}
		case "zwlr_virtual_pointer_manager_v1":
			e.vpVersion = min(version, 2)
			e.vpManager, err = e.bind(name, iface, e.vpVersion)
		case "zwp_virtual_keyboard_manager_v1":
			e.vkManager, err = e.bind(name, iface, 1)
		case "zxdg_output_manager_v1":
			e.xdgManager, err = e.bind(name, iface, min(version, 3))
			for _, o := range e.outputs {
				err = errors.Join(err, e.getXdgOutput(o))
			}
		case "wl_output":
			o := &wlOutput{global: name}
			if o.obj, err = e.bind(name, iface, min(version, 4)); err == nil {
				e.outputs[name] = o
				err = e.getXdgOutput(o)
			}
		}
		return err
	case m.Obj == e.registry && m.Opcode == 1: // global_remove
		name := wlwire.NewReader(m.Args).U32()
		if o, ok := e.outputs[name]; ok {
			delete(e.outputs, name)
			if o.pointer != 0 {
				_ = e.conn.Send(o.pointer, 8, nil) // destroy
			}
		}
	default:
		for _, o := range e.outputs {
			if m.Obj != o.xdg {
				continue
			}
			r := wlwire.NewReader(m.Args)
			switch m.Opcode {
			case 0: // logical_position
				o.x, o.y = r.I32(), r.I32()
			case 1: // logical_size
				o.w, o.h = r.I32(), r.I32()
				o.logical = true
			case 3: // name
				o.name = r.Str()
			}
		}
	}
	return nil
}

func (e *linuxExecutor) getXdgOutput(o *wlOutput) error {
	if e.xdgManager == 0 || o.xdg != 0 {
		return nil
	}
	o.xdg = e.conn.NewID()
	return e.conn.Send(e.xdgManager, 1, (&wlwire.Args{}).U32(o.xdg).U32(o.obj))
}

func (e *linuxExecutor) ensureKeyboard() error {
	if e.keyboard != 0 {
		return nil
	}
	e.keyboard = e.conn.NewID()
	if err := e.conn.Send(e.vkManager, 0, (&wlwire.Args{}).U32(e.seat).U32(e.keyboard)); err != nil {
		return err
	}
	maps, _ := buildKeymaps("")
	return e.uploadKeymap(maps[0].text)
}

func (e *linuxExecutor) uploadKeymap(text string) error {
	if text == e.keymapText {
		return nil
	}
	fd, err := unix.MemfdCreate("dive-keymap", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return fmt.Errorf("executor: keymap memfd: %w", err)
	}
	f := os.NewFile(uintptr(fd), "dive-keymap")
	defer f.Close()
	data := append([]byte(text), 0)
	if _, err := f.Write(data); err != nil {
		return err
	}
	_, _ = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE|unix.F_SEAL_SEAL)
	if err := e.conn.SendWithFD(e.keyboard, vkKeymap, (&wlwire.Args{}).U32(xkbKeymapFormatV1).U32(uint32(len(data))), int(f.Fd())); err != nil {
		return err
	}
	e.keymapText = text
	return nil
}

// pointerFor returns the virtual pointer and output-relative position for a desktop point.
func (e *linuxExecutor) pointerFor(p domain.Point) (ptr uint32, x, y, w, h float64, err error) {
	if !isFinite(p.X) || !isFinite(p.Y) {
		return 0, 0, 0, 0, 0, errors.New("executor: non-finite target coordinates")
	}
	if e.vpVersion >= 2 {
		for _, o := range e.outputs {
			if !o.contains(p) {
				continue
			}
			if o.pointer == 0 {
				o.pointer = e.conn.NewID()
				if err := e.conn.Send(e.vpManager, 2, (&wlwire.Args{}).U32(e.seat).U32(o.obj).U32(o.pointer)); err != nil {
					return 0, 0, 0, 0, 0, err
				}
			}
			return o.pointer, p.X - float64(o.x), p.Y - float64(o.y), float64(o.w), float64(o.h), nil
		}
		return 0, 0, 0, 0, 0, errPointOffscreen
	}
	// v1: wlroots maps absolute motion over the bounding box of all outputs.
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	on := false
	for _, o := range e.outputs {
		if !o.logical {
			continue
		}
		on = on || o.contains(p)
		minX, minY = math.Min(minX, float64(o.x)), math.Min(minY, float64(o.y))
		maxX, maxY = math.Max(maxX, float64(o.x+o.w)), math.Max(maxY, float64(o.y+o.h))
	}
	if !on {
		return 0, 0, 0, 0, 0, errPointOffscreen
	}
	if e.anyPointer == 0 {
		e.anyPointer = e.conn.NewID()
		if err := e.conn.Send(e.vpManager, 0, (&wlwire.Args{}).U32(e.seat).U32(e.anyPointer)); err != nil {
			return 0, 0, 0, 0, 0, err
		}
	}
	return e.anyPointer, p.X - minX, p.Y - minY, maxX - minX, maxY - minY, nil
}

// absoluteFrame converts an output-relative position to motion_absolute arguments with 1/64 px
// precision, clamped inside the output.
func absoluteFrame(x, y, w, h float64) (ux, uy, ew, eh uint32) {
	const sub = 64
	ew, eh = uint32(math.Max(1, math.Round(w*sub))), uint32(math.Max(1, math.Round(h*sub)))
	cx := math.Min(math.Max(math.Round(x*sub), 0), float64(ew-1))
	cy := math.Min(math.Max(math.Round(y*sub), 0), float64(eh-1))
	return uint32(cx), uint32(cy), ew, eh
}

func (e *linuxExecutor) warp(p domain.Point) (uint32, error) {
	ptr, x, y, w, h, err := e.pointerFor(p)
	if err != nil {
		return 0, err
	}
	ux, uy, ew, eh := absoluteFrame(x, y, w, h)
	if err := e.conn.Send(ptr, vpMotionAbsolute, (&wlwire.Args{}).U32(e.now()).U32(ux).U32(uy).U32(ew).U32(eh)); err != nil {
		return 0, err
	}
	if err := e.conn.Send(ptr, vpFrame, nil); err != nil {
		return 0, err
	}
	e.cursor, e.hasCursor = p, true
	return ptr, nil
}

// moveTo glides from the last position Dive set (Wayland does not reveal the real cursor) to the
// target, and returns the pointer device that ended there.
func (e *linuxExecutor) moveTo(ctx context.Context, to domain.Point, preset domain.SpeedPreset) (uint32, error) {
	if _, _, _, _, _, err := e.pointerFor(to); err != nil {
		return 0, err
	}
	from := to
	if e.hasCursor {
		from = e.cursor
	}
	pts, stepDelay := InterpolatePath(from, to, preset)
	if e.opts.StepIntervalOverride > 0 {
		stepDelay = e.opts.StepIntervalOverride
	}
	var ptr uint32
	for i, pt := range pts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		p, err := e.warp(pt)
		if errors.Is(err, errPointOffscreen) && i < len(pts)-1 {
			continue // the path crosses a gap between outputs
		}
		if err != nil {
			return 0, err
		}
		ptr = p
		if i < len(pts)-1 && stepDelay > 0 {
			if err := sleepContext(ctx, stepDelay); err != nil {
				return 0, err
			}
		}
	}
	return ptr, nil
}

func (e *linuxExecutor) button(ptr, code uint32, pressed bool) error {
	state := uint32(0)
	if pressed {
		state = 1
	}
	if err := e.conn.Send(ptr, vpButton, (&wlwire.Args{}).U32(e.now()).U32(code).U32(state)); err != nil {
		return err
	}
	return e.conn.Send(ptr, vpFrame, nil)
}

func (e *linuxExecutor) key(keycode uint32, pressed bool) error {
	state := uint32(0)
	if pressed {
		state = 1
	}
	return e.conn.Send(e.keyboard, vkKey, (&wlwire.Args{}).U32(e.now()).U32(keycode-evdevOffset).U32(state))
}

// baseKey presses or releases a base-layout key, keeping the modifier state in step.
func (e *linuxExecutor) baseKey(keycode, mod uint32, pressed bool) error {
	if err := e.key(keycode, pressed); err != nil {
		return err
	}
	if mod == 0 {
		return nil
	}
	if pressed {
		e.mods |= mod
	} else {
		e.mods &^= mod
	}
	return e.conn.Send(e.keyboard, vkModifiers, (&wlwire.Args{}).U32(e.mods).U32(0).U32(0).U32(0))
}

func buttonCode(name string) uint32 {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "right":
		return btnRight
	case "middle":
		return btnMiddle
	default:
		return btnLeft
	}
}

func (e *linuxExecutor) Execute(ctx context.Context, act domain.Action) (domain.Outcome, error) {
	if err := ctx.Err(); err != nil {
		return domain.OutcomeNotStarted, err
	}
	if act.Kind == domain.ActionFocusWindow {
		if err := niriFocusWindow(ctx, act.TargetWindowID, act.TargetPID); err != nil {
			return domain.OutcomeFailed, err
		}
		return domain.OutcomeSubmitted, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.session(ctx); err != nil {
		return domain.OutcomeNotStarted, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = e.conn.SetDeadline(deadline)
	e.setAutomation(true)
	defer e.setAutomation(false)

	outcome, err := e.execute(ctx, act)
	// Confirm the compositor processed everything (and surface protocol errors).
	if rtErr := e.conn.Roundtrip(e.handleEvent); rtErr != nil {
		e.reset()
		if err == nil {
			return domain.OutcomeUnknown, rtErr
		}
	}
	return outcome, err
}

func (e *linuxExecutor) execute(ctx context.Context, act domain.Action) (domain.Outcome, error) {
	switch act.Kind {
	case domain.ActionMove:
		if _, err := e.moveTo(ctx, act.TargetPoint, act.Speed); err != nil {
			return failedOrRejected(err), err
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionClick, domain.ActionDoubleClick, domain.ActionRightClick:
		ptr, err := e.moveTo(ctx, act.TargetPoint, act.Speed)
		if err != nil {
			return failedOrRejected(err), err
		}
		code := buttonCode(act.MouseButton)
		if act.Kind == domain.ActionRightClick {
			code = btnRight
		}
		clicks := 1
		if act.Kind == domain.ActionDoubleClick {
			clicks = 2
		}
		for i := 0; i < clicks; i++ {
			if err := ctx.Err(); err != nil {
				return domain.OutcomeUnknown, err
			}
			if err := e.button(ptr, code, true); err != nil {
				return domain.OutcomeFailed, err
			}
			if act.Hold && i == clicks-1 {
				return domain.OutcomeSubmitted, nil
			}
			if err := e.button(ptr, code, false); err != nil {
				return domain.OutcomeUnknown, err
			}
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionDrag:
		ptr, err := e.moveTo(ctx, act.TargetPoint, act.Speed)
		if err != nil {
			return failedOrRejected(err), err
		}
		if _, _, _, _, _, err := e.pointerFor(act.EndPoint); err != nil {
			return domain.OutcomeRejected, err
		}
		if err := e.button(ptr, btnLeft, true); err != nil {
			return domain.OutcomeFailed, err
		}
		endPtr, err := e.moveTo(ctx, act.EndPoint, act.Speed)
		if err != nil {
			_ = e.button(ptr, btnLeft, false)
			return domain.OutcomeUnknown, err
		}
		if !act.Hold {
			if err := e.button(endPtr, btnLeft, false); err != nil {
				return domain.OutcomeUnknown, err
			}
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionScroll:
		ptr := uint32(0)
		if act.TargetPoint.X != 0 || act.TargetPoint.Y != 0 {
			p, err := e.moveTo(ctx, act.TargetPoint, act.Speed)
			if err != nil {
				return failedOrRejected(err), err
			}
			ptr = p
		} else if e.hasCursor {
			p, err := e.warp(e.cursor)
			if err != nil {
				return failedOrRejected(err), err
			}
			ptr = p
		} else {
			return domain.OutcomeRejected, fmt.Errorf("%w: scroll needs a target point on Wayland", broker.ErrUnsupportedAction)
		}
		// Dive's convention (as on macOS and Windows): positive DeltaY scrolls up, positive DeltaX
		// scrolls right. Wayland's vertical axis grows downward.
		steps := []struct {
			axis uint32
			n    int32
		}{{axisVertical, -int32(math.Round(act.DeltaY))}, {axisHorizontal, int32(math.Round(act.DeltaX))}}
		sent := false
		for _, s := range steps {
			if s.n == 0 {
				continue
			}
			sent = true
			if err := e.conn.Send(ptr, vpAxisSource, (&wlwire.Args{}).U32(axisSourceWheel)); err != nil {
				return domain.OutcomeFailed, err
			}
			if err := e.conn.Send(ptr, vpAxisDiscrete, (&wlwire.Args{}).U32(e.now()).U32(s.axis).Fixed(float64(s.n)*scrollStepValue).I32(s.n)); err != nil {
				return domain.OutcomeFailed, err
			}
		}
		if sent {
			if err := e.conn.Send(ptr, vpFrame, nil); err != nil {
				return domain.OutcomeFailed, err
			}
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionPress:
		if len(act.Keys) != 1 {
			return domain.OutcomeRejected, broker.ErrUnsupportedAction
		}
		kc, mod, ok := baseKeycode(act.Keys[0])
		if !ok {
			return domain.OutcomeRejected, fmt.Errorf("%w: unknown key %q", broker.ErrUnsupportedAction, act.Keys[0])
		}
		if err := e.uploadKeymap(e.baseKeymap()); err != nil {
			return domain.OutcomeFailed, err
		}
		if err := e.baseKey(kc, mod, true); err != nil {
			return domain.OutcomeFailed, err
		}
		if act.Hold {
			return domain.OutcomeSubmitted, nil
		}
		if err := e.baseKey(kc, mod, false); err != nil {
			return domain.OutcomeUnknown, err
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionHotkey:
		if len(act.Keys) == 0 {
			return domain.OutcomeRejected, broker.ErrUnsupportedAction
		}
		type kk struct{ kc, mod uint32 }
		keys := make([]kk, 0, len(act.Keys))
		for _, k := range act.Keys {
			kc, mod, ok := baseKeycode(k)
			if !ok {
				return domain.OutcomeRejected, fmt.Errorf("%w: unknown key %q", broker.ErrUnsupportedAction, k)
			}
			keys = append(keys, kk{kc, mod})
		}
		if err := e.uploadKeymap(e.baseKeymap()); err != nil {
			return domain.OutcomeFailed, err
		}
		for _, k := range keys {
			if err := e.baseKey(k.kc, k.mod, true); err != nil {
				return domain.OutcomeFailed, err
			}
		}
		if act.Hold {
			return domain.OutcomeSubmitted, nil
		}
		for i := len(keys) - 1; i >= 0; i-- {
			if err := e.baseKey(keys[i].kc, keys[i].mod, false); err != nil {
				return domain.OutcomeUnknown, err
			}
		}
		return domain.OutcomeSubmitted, nil

	case domain.ActionText:
		if e.mods != 0 {
			return domain.OutcomeRejected, errors.New("executor: modifier keys are held; release them before typing text")
		}
		text := strings.ReplaceAll(act.Text, "\r\n", "\n")
		maps, err := buildKeymaps(text)
		if err != nil {
			return domain.OutcomeRejected, err
		}
		typed, err := e.typeText(ctx, text, maps)
		if err != nil {
			if typed == 0 {
				return domain.OutcomeFailed, err
			}
			return domain.OutcomeUnknown, err
		}
		return domain.OutcomeSubmitted, nil

	default:
		return domain.OutcomeRejected, broker.ErrUnsupportedAction
	}
}

// typeText types text in order. Base-layout characters have the same keycode in every keymap;
// other characters switch to the keymap that carries them, after a roundtrip so the focused
// client has applied the keys typed with the previous one.
func (e *linuxExecutor) typeText(ctx context.Context, text string, maps []xkbKeymap) (int, error) {
	cur := -1
	for i, km := range maps {
		if km.text == e.keymapText {
			cur = i
		}
	}
	if cur < 0 {
		if err := e.uploadKeymap(maps[0].text); err != nil {
			return 0, err
		}
		cur = 0
	}
	typed := 0
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return typed, err
		}
		kc, ok := baseRuneKeycode(r)
		if !ok {
			if kc, ok = maps[cur].chars[r]; !ok {
				for i, km := range maps {
					if c, has := km.chars[r]; has {
						if err := e.conn.Roundtrip(e.handleEvent); err != nil {
							return typed, err
						}
						if err := e.uploadKeymap(km.text); err != nil {
							return typed, err
						}
						cur, kc, ok = i, c, true
						break
					}
				}
			}
		}
		if !ok {
			return typed, fmt.Errorf("executor: no keycode for %U", r)
		}
		if err := e.key(kc, true); err != nil {
			return typed, err
		}
		if err := e.key(kc, false); err != nil {
			return typed + 1, err
		}
		typed++
		if err := sleepContext(ctx, textKeyDelay); err != nil {
			return typed, err
		}
	}
	return typed, nil
}

func (e *linuxExecutor) baseKeymap() string {
	maps, _ := buildKeymaps("")
	return maps[0].text
}

func failedOrRejected(err error) domain.Outcome {
	if errors.Is(err, errPointOffscreen) {
		return domain.OutcomeRejected
	}
	return domain.OutcomeFailed
}

func (e *linuxExecutor) ReleaseKey(key string) error {
	kc, mod, ok := baseKeycode(key)
	if !ok {
		return fmt.Errorf("%w: unknown key %q", broker.ErrInvalidInputToken, key)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.session(context.Background()); err != nil {
		return err
	}
	e.setAutomation(true)
	defer e.setAutomation(false)
	// Releasing a key that is not down is harmless, so this also serves keys a crashed broker
	// pressed: base-layout keycodes are the same in every Dive keymap.
	if err := e.uploadKeymap(e.baseKeymap()); err != nil {
		return err
	}
	if err := e.baseKey(kc, mod, false); err != nil {
		return err
	}
	return e.conn.Roundtrip(e.handleEvent)
}

func (e *linuxExecutor) ReleaseButton(button string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.session(context.Background()); err != nil {
		return err
	}
	e.setAutomation(true)
	defer e.setAutomation(false)
	code := buttonCode(button)
	// Release on every pointer device Dive has, so it lands wherever the press came from.
	ptrs := []uint32{}
	for _, o := range e.outputs {
		if o.pointer != 0 {
			ptrs = append(ptrs, o.pointer)
		}
	}
	if e.anyPointer != 0 {
		ptrs = append(ptrs, e.anyPointer)
	}
	if len(ptrs) == 0 {
		// Fresh process (supervisor recovery): any output's pointer carries the release to the seat.
		at := e.cursor
		if !e.hasCursor {
			for _, o := range e.outputs {
				if o.logical {
					at = domain.Point{X: float64(o.x) + float64(o.w)/2, Y: float64(o.y) + float64(o.h)/2}
					break
				}
			}
		}
		ptr, _, _, _, _, err := e.pointerFor(at)
		if err != nil {
			return err
		}
		ptrs = append(ptrs, ptr)
	}
	for _, p := range ptrs {
		if err := e.button(p, code, false); err != nil {
			return err
		}
	}
	return e.conn.Roundtrip(e.handleEvent)
}

// niriFocusWindow focuses a niri window by id and verifies the focused window and PID afterwards.
func niriFocusWindow(ctx context.Context, windowID string, targetPID int) error {
	if targetPID <= 0 {
		return errors.New("linux focus: missing broker-authoritative target_pid")
	}
	idStr, ok := strings.CutPrefix(strings.TrimSpace(windowID), "niri:")
	if !ok {
		return fmt.Errorf("linux focus: unsupported window id %q (focus needs niri)", windowID)
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return fmt.Errorf("linux focus: invalid window id %q", windowID)
	}
	var win *struct {
		ID  uint64 `json:"id"`
		PID int    `json:"pid"`
	}
	var windows []struct {
		ID  uint64 `json:"id"`
		PID int    `json:"pid"`
	}
	if err := niriCall(ctx, "Windows", &windows); err != nil {
		return err
	}
	found := false
	for _, w := range windows {
		if w.ID == id {
			if w.PID != targetPID {
				return fmt.Errorf("linux focus: window pid mismatch (want=%d got=%d)", targetPID, w.PID)
			}
			found = true
		}
	}
	if !found {
		return errors.New("linux focus: target window no longer exists")
	}
	var handled string
	if err := niriCallRaw(ctx, map[string]any{"Action": map[string]any{"FocusWindow": map[string]any{"id": id}}}, &handled); err != nil {
		return err
	}
	deadline := time.Now().Add(150 * time.Millisecond)
	for {
		if err := niriCall(ctx, "FocusedWindow", &win); err == nil && win != nil && win.ID == id && win.PID == targetPID {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("linux focus: focus verification failed for target pid %d", targetPID)
		}
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			return err
		}
	}
}

func niriCall(ctx context.Context, request string, out any) error {
	var reply map[string]json.RawMessage
	if err := niriCallRaw(ctx, request, &reply); err != nil {
		return err
	}
	raw, ok := reply[request]
	if !ok {
		return fmt.Errorf("linux focus: niri reply lacks %s", request)
	}
	return json.Unmarshal(raw, out)
}

// niriCallRaw sends one request and decodes the Ok payload into out.
func niriCallRaw(ctx context.Context, request any, out any) error {
	path := strings.TrimSpace(os.Getenv("NIRI_SOCKET"))
	if path == "" {
		return errors.New("linux focus: NIRI_SOCKET unset (focus_window needs niri)")
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("linux focus: niri IPC: %w", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	req, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if _, err := c.Write(append(req, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(c, 256<<10).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}
	var reply struct {
		Ok  json.RawMessage `json:"Ok"`
		Err *string         `json:"Err"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return err
	}
	if reply.Err != nil {
		return fmt.Errorf("linux focus: niri: %s", *reply.Err)
	}
	return json.Unmarshal(reply.Ok, out)
}
