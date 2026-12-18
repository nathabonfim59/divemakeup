//go:build linux

package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/platform/observe/wlwire"
)

// fakeCompositor speaks just enough Wayland to stand in for niri/sway: it advertises a seat, the
// virtual input managers and two outputs, and records every virtual input request.
type fakeCompositor struct {
	t       *testing.T
	mu      sync.Mutex
	ifaces  map[uint32]string // client object id -> interface
	outputs map[uint32]int    // wl_output object id -> output index
	ptrOut  map[uint32]int    // virtual pointer id -> output index
	events  []string
	keymaps []string
	vpVer   uint32
}

type fakeOutput struct {
	name       string
	x, y, w, h int32
}

var fakeOutputs = []fakeOutput{
	{"eDP-1", 0, 0, 1536, 960},
	{"DP-7", 1536, -26, 3440, 1440},
}

func startFakeCompositor(t *testing.T, vpVersion uint32) *fakeCompositor {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wayland-test")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("WAYLAND_DISPLAY", path)
	fc := &fakeCompositor{t: t, ifaces: map[uint32]string{}, outputs: map[uint32]int{}, ptrOut: map[uint32]int{}, vpVer: vpVersion}
	go func() {
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			go fc.serve(c)
		}
	}()
	return fc
}

func (fc *fakeCompositor) log(format string, args ...any) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.events = append(fc.events, strings.TrimSpace(sprintf(format, args...)))
}

func (fc *fakeCompositor) Events() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]string(nil), fc.events...)
}

func (fc *fakeCompositor) serve(c *net.UnixConn) {
	defer c.Close()
	var buf []byte
	var fds []int
	send := func(obj uint32, op uint16, a *wlwire.Args) {
		var p []byte
		if a != nil {
			p = a.Bytes()
		}
		_, _ = c.Write(wlwire.Encode(obj, op, p))
	}
	for {
		b := make([]byte, 4096)
		oob := make([]byte, 256)
		n, oobn, _, _, err := c.ReadMsgUnix(b, oob)
		if err != nil {
			return
		}
		if oobn > 0 {
			msgs, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for _, m := range msgs {
				got, _ := syscall.ParseUnixRights(&m)
				fds = append(fds, got...)
			}
		}
		buf = append(buf, b[:n]...)
		for {
			m, rest, ok, err := wlwire.Parse(buf)
			if err != nil || !ok {
				break
			}
			buf = rest
			r := wlwire.NewReader(m.Args)
			fc.mu.Lock()
			iface := fc.ifaces[m.Obj]
			fc.mu.Unlock()
			switch {
			case m.Obj == wlwire.DisplayID && m.Opcode == 1: // get_registry
				reg := r.U32()
				fc.mu.Lock()
				fc.ifaces[reg] = "wl_registry"
				fc.mu.Unlock()
				globals := []struct {
					iface string
					ver   uint32
				}{{"wl_seat", 7}, {"zwlr_virtual_pointer_manager_v1", fc.vpVer}, {"zwp_virtual_keyboard_manager_v1", 1}, {"wl_output", 4}, {"wl_output", 4}, {"zxdg_output_manager_v1", 3}}
				for i, g := range globals {
					send(reg, 0, (&wlwire.Args{}).U32(uint32(i+1)).Str(g.iface).U32(g.ver))
				}
			case m.Obj == wlwire.DisplayID && m.Opcode == 0: // sync
				send(r.U32(), 0, (&wlwire.Args{}).U32(0))
			case iface == "wl_registry" && m.Opcode == 0: // bind
				name, ifc, _, id := r.U32(), r.Str(), r.U32(), r.U32()
				fc.mu.Lock()
				fc.ifaces[id] = ifc
				if ifc == "wl_output" {
					fc.outputs[id] = int(name) - 4 // globals 4 and 5
				}
				fc.mu.Unlock()
			case iface == "zxdg_output_manager_v1" && m.Opcode == 1: // get_xdg_output
				id, out := r.U32(), r.U32()
				fc.mu.Lock()
				o := fakeOutputs[fc.outputs[out]]
				fc.mu.Unlock()
				send(id, 0, (&wlwire.Args{}).I32(o.x).I32(o.y))
				send(id, 1, (&wlwire.Args{}).I32(o.w).I32(o.h))
				send(id, 3, (&wlwire.Args{}).Str(o.name))
				send(id, 2, nil)
			case iface == "zwlr_virtual_pointer_manager_v1" && m.Opcode == 2: // create with output
				_, out, id := r.U32(), r.U32(), r.U32()
				fc.mu.Lock()
				fc.ifaces[id] = "ptr"
				fc.ptrOut[id] = fc.outputs[out]
				fc.mu.Unlock()
			case iface == "zwlr_virtual_pointer_manager_v1" && m.Opcode == 0: // create (v1)
				_, id := r.U32(), r.U32()
				fc.mu.Lock()
				fc.ifaces[id] = "ptr"
				fc.ptrOut[id] = -1
				fc.mu.Unlock()
			case iface == "zwp_virtual_keyboard_manager_v1" && m.Opcode == 0:
				_, id := r.U32(), r.U32()
				fc.mu.Lock()
				fc.ifaces[id] = "kbd"
				fc.mu.Unlock()
			case iface == "ptr":
				fc.mu.Lock()
				out := fc.ptrOut[m.Obj]
				fc.mu.Unlock()
				switch m.Opcode {
				case vpMotionAbsolute:
					_, x, y, w, h := r.U32(), r.U32(), r.U32(), r.U32(), r.U32()
					fc.log("abs out=%d %.1f,%.1f of %.0fx%.0f", out, float64(x)/64, float64(y)/64, float64(w)/64, float64(h)/64)
				case vpButton:
					_, code, state := r.U32(), r.U32(), r.U32()
					fc.log("button out=%d %#x %d", out, code, state)
				case vpAxisDiscrete:
					_, axis, value, disc := r.U32(), r.U32(), r.I32(), r.I32()
					fc.log("axis %d value=%d discrete=%d", axis, value/256, disc)
				}
			case iface == "kbd":
				switch m.Opcode {
				case vkKeymap:
					_, size := r.U32(), r.U32()
					if len(fds) == 0 {
						fc.t.Errorf("keymap without fd")
						continue
					}
					fd := fds[0]
					fds = fds[1:]
					data := make([]byte, size)
					_, _ = syscall.Pread(fd, data, 0)
					_ = syscall.Close(fd)
					fc.mu.Lock()
					fc.keymaps = append(fc.keymaps, strings.TrimRight(string(data), "\x00"))
					fc.mu.Unlock()
					fc.log("keymap")
				case vkKey:
					_, key, state := r.U32(), r.U32(), r.U32()
					fc.log("key %d %d", key+evdevOffset, state)
				case vkModifiers:
					fc.log("mods %d", r.U32())
				}
			}
		}
	}
}

func sprintf(format string, args ...any) string {
	return strings.TrimSpace(fmtSprintf(format, args...))
}

func newTestExecutor() *linuxExecutor {
	return newNativeExecutor(Options{StepIntervalOverride: time.Microsecond}).(*linuxExecutor)
}

func filterEvents(evs []string, prefix ...string) []string {
	var out []string
	for _, e := range evs {
		for _, p := range prefix {
			if strings.HasPrefix(e, p) {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

func TestLinuxExecutorClickLandsOnTheRightOutput(t *testing.T) {
	fc := startFakeCompositor(t, 2)
	e := newTestExecutor()
	var automation []bool
	e.opts.OnAutomationState = func(a bool) { automation = append(automation, a) }

	out, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: 2000, Y: 400}, Speed: domain.SpeedFast})
	if err != nil || out != domain.OutcomeSubmitted {
		t.Fatalf("click: %v %v", out, err)
	}
	evs := fc.Events()
	abs := filterEvents(evs, "abs")
	if len(abs) != 1 || abs[0] != "abs out=1 464.0,426.0 of 3440x1440" {
		t.Fatalf("pointer motion %v, want one absolute move to DP-7 at (464,426) output-relative", abs)
	}
	if got := filterEvents(evs, "button"); len(got) != 2 || got[0] != "button out=1 0x110 1" || got[1] != "button out=1 0x110 0" {
		t.Fatalf("buttons %v", got)
	}
	if len(automation) != 2 || !automation[0] || automation[1] {
		t.Fatalf("automation state %v, want [true false]", automation)
	}

	// A later move glides from where Dive left the pointer, crossing to eDP-1.
	if _, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionMove, TargetPoint: domain.Point{X: 100, Y: 100}, Speed: domain.SpeedFast}); err != nil {
		t.Fatal(err)
	}
	abs = filterEvents(fc.Events(), "abs")
	if len(abs) < 3 || abs[len(abs)-1] != "abs out=0 100.0,100.0 of 1536x960" {
		t.Fatalf("glide %v", abs)
	}
}

func TestLinuxExecutorRejectsOffscreenTargets(t *testing.T) {
	startFakeCompositor(t, 2)
	e := newTestExecutor()
	out, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: 100, Y: 1000}})
	if !errors.Is(err, errPointOffscreen) || out != domain.OutcomeRejected {
		t.Fatalf("got %v %v, want rejected offscreen (below eDP-1)", out, err)
	}
}

func TestLinuxExecutorV1PointerUsesLayoutBox(t *testing.T) {
	fc := startFakeCompositor(t, 1)
	e := newTestExecutor()
	if _, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionMove, TargetPoint: domain.Point{X: 2000, Y: 400}}); err != nil {
		t.Fatal(err)
	}
	// Layout box: x 0..4976, y -26..1414.
	if abs := filterEvents(fc.Events(), "abs"); len(abs) != 1 || abs[0] != "abs out=-1 2000.0,426.0 of 4976x1440" {
		t.Fatalf("v1 motion %v", abs)
	}
}

func TestLinuxExecutorScrollDirections(t *testing.T) {
	fc := startFakeCompositor(t, 2)
	e := newTestExecutor()
	if _, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionScroll, TargetPoint: domain.Point{X: 10, Y: 10}, DeltaY: 3, DeltaX: -2}); err != nil {
		t.Fatal(err)
	}
	got := filterEvents(fc.Events(), "axis")
	want := []string{"axis 0 value=-45 discrete=-3", "axis 1 value=-30 discrete=-2"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("axis %v, want %v (positive DeltaY scrolls up)", got, want)
	}
}

func TestLinuxExecutorHotkeyModifiers(t *testing.T) {
	fc := startFakeCompositor(t, 2)
	e := newTestExecutor()
	if _, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionHotkey, Keys: []string{"ctrl", "shift", "t"}}); err != nil {
		t.Fatal(err)
	}
	ctrl, _, _ := baseKeycode("ctrl")
	shift, _, _ := baseKeycode("shift")
	tk, _, _ := baseKeycode("t")
	got := filterEvents(fc.Events(), "key ", "mods")
	want := []string{
		sprintf("key %d 1", ctrl), "mods 4",
		sprintf("key %d 1", shift), "mods 5",
		sprintf("key %d 1", tk), sprintf("key %d 0", tk),
		sprintf("key %d 0", shift), "mods 4",
		sprintf("key %d 0", ctrl), "mods 0",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("hotkey\n got %v\nwant %v", got, want)
	}
}

func TestLinuxExecutorTypesTextInOrderAcrossKeymaps(t *testing.T) {
	fc := startFakeCompositor(t, 2)
	e := newTestExecutor()
	// More distinct characters than one keymap holds, with an early character repeated at the end.
	var b strings.Builder
	b.WriteString("Olá ")
	for r := rune(0x4e00); r < 0x4e00+200; r++ {
		b.WriteRune(r)
	}
	b.WriteString(" é\n")
	text := b.String()
	if _, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionText, Text: text}); err != nil {
		t.Fatal(err)
	}
	fc.mu.Lock()
	keymaps := append([]string(nil), fc.keymaps...)
	fc.mu.Unlock()
	if len(keymaps) < 3 {
		t.Fatalf("expected base + two text keymaps, got %d", len(keymaps))
	}
	// Replay the key presses through the keymaps actually uploaded and compare with the text.
	cur := map[uint32]string{}
	var typed []string
	for _, ev := range fc.Events() {
		switch {
		case ev == "keymap":
			cur = keycodeSyms(keymaps[0])
			keymaps = keymaps[1:]
		case strings.HasPrefix(ev, "key ") && strings.HasSuffix(ev, " 1"):
			var kc uint32
			_, _ = sscanf(ev, "key %d 1", &kc)
			typed = append(typed, cur[kc])
		}
	}
	var want []string
	for _, r := range text {
		want = append(want, symForTest(r))
	}
	if strings.Join(typed, " ") != strings.Join(want, " ") {
		t.Fatalf("typed sequence differs from text:\n got %v\nwant %v", typed[:min(12, len(typed))], want[:min(12, len(want))])
	}
}

// keycodeSyms maps keycodes to keysym names from a rendered keymap.
func keycodeSyms(km string) map[uint32]string {
	out := map[uint32]string{}
	for _, line := range strings.Split(km, "\n") {
		var kc uint32
		var sym string
		if n, _ := sscanf(strings.TrimSpace(line), "key <K%d> { [ %s ] };", &kc, &sym); n == 2 {
			out[kc] = sym
		}
	}
	return out
}

func symForTest(r rune) string {
	switch {
	case r == '\n':
		return "Return"
	case r == ' ':
		return "space"
	case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
		return string(r)
	}
	return textKeysymName(r)
}

func TestLinuxExecutorReleaseKeyFromFreshProcess(t *testing.T) {
	fc := startFakeCompositor(t, 2)
	e := newTestExecutor() // as dive-supervisor: no prior presses in this process
	if err := e.ReleaseKey("shift"); err != nil {
		t.Fatal(err)
	}
	if err := e.ReleaseButton("left"); err != nil {
		t.Fatal(err)
	}
	shift, _, _ := baseKeycode("shift")
	got := filterEvents(fc.Events(), "key ", "button")
	if len(got) != 2 || got[0] != sprintf("key %d 0", shift) || !strings.HasPrefix(got[1], "button") || !strings.HasSuffix(got[1], "0x110 0") {
		t.Fatalf("release events %v", got)
	}
}

func TestLinuxExecutorNoVirtualInput(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", filepath.Join(t.TempDir(), "missing"))
	e := newTestExecutor()
	if out, err := e.Execute(context.Background(), domain.Action{Kind: domain.ActionMove, TargetPoint: domain.Point{X: 1, Y: 1}}); err == nil || out != domain.OutcomeNotStarted {
		t.Fatalf("got %v %v, want not started", out, err)
	}
}

// fakeNiriFocus serves niri IPC for focus tests.
func fakeNiriFocus(t *testing.T, windows []map[string]any, focusOK bool) *[]string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "niri.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("NIRI_SOCKET", path)
	var mu sync.Mutex
	var log []string
	focused := map[string]any(nil)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			var req any
			_ = json.Unmarshal(line, &req)
			var reply any
			switch v := req.(type) {
			case string:
				mu.Lock()
				log = append(log, v)
				mu.Unlock()
				if v == "Windows" {
					reply = map[string]any{"Ok": map[string]any{"Windows": windows}}
				} else {
					reply = map[string]any{"Ok": map[string]any{"FocusedWindow": focused}}
				}
			case map[string]any:
				mu.Lock()
				log = append(log, "Action")
				mu.Unlock()
				id := v["Action"].(map[string]any)["FocusWindow"].(map[string]any)["id"]
				for _, w := range windows {
					if focusOK && w["id"] == id {
						focused = w
					}
				}
				reply = map[string]any{"Ok": "Handled"}
			}
			body, _ := json.Marshal(reply)
			_, _ = c.Write(append(body, '\n'))
			_ = c.Close()
		}
	}()
	return &log
}

func TestNiriFocusWindowVerifiesPIDAndFocus(t *testing.T) {
	windows := []map[string]any{{"id": float64(26), "pid": float64(4242)}}
	fakeNiriFocus(t, windows, true)
	if err := niriFocusWindow(context.Background(), "niri:26", 4242); err != nil {
		t.Fatalf("focus: %v", err)
	}
	if err := niriFocusWindow(context.Background(), "niri:26", 999); err == nil || !strings.Contains(err.Error(), "pid mismatch") {
		t.Fatalf("pid mismatch not caught: %v", err)
	}
	if err := niriFocusWindow(context.Background(), "hwnd:0x10", 4242); err == nil {
		t.Fatal("non-niri ids must be rejected")
	}
	fakeNiriFocus(t, windows, false)
	if err := niriFocusWindow(context.Background(), "niri:26", 4242); err == nil || !strings.Contains(err.Error(), "verification failed") {
		t.Fatalf("unconfirmed focus must fail: %v", err)
	}
}

func fmtSprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

func sscanf(s, format string, args ...any) (int, error) { return fmt.Sscanf(s, format, args...) }
