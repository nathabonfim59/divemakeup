//go:build linux

package takeover

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
)

func TestClassifyEvdevPrefersUdev(t *testing.T) {
	cases := []struct {
		name string
		udev map[string]string
		want evdevKind
	}{
		{"keyboard", map[string]string{"ID_INPUT": "1", "ID_INPUT_KEYBOARD": "1", "ID_INPUT_KEY": "1"}, evdevKeyboard},
		{"touchpad", map[string]string{"ID_INPUT": "1", "ID_INPUT_TOUCHPAD": "1"}, evdevPointer},
		{"combo receiver", map[string]string{"ID_INPUT": "1", "ID_INPUT_KEYBOARD": "1", "ID_INPUT_MOUSE": "1"}, evdevBoth},
		{"power button", map[string]string{"ID_INPUT": "1", "ID_INPUT_KEY": "1"}, evdevIgnore},
		{"lid switch", map[string]string{"ID_INPUT": "1", "ID_INPUT_SWITCH": "1"}, evdevIgnore},
		{"accelerometer", map[string]string{"ID_INPUT": "1", "ID_INPUT_ACCELEROMETER": "1", "ID_INPUT_MOUSE": "1"}, evdevIgnore},
	}
	for _, c := range cases {
		if got := classifyEvdev(c.udev, nil, nil, nil); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestClassifyEvdevCapabilityFallback(t *testing.T) {
	// A real laptop keyboard's key bitmap and a mouse's rel bitmap, as sysfs prints them.
	kbd := parseCapBitmap("402000000 3803078f800d001 feffffdfffefffff fffffffffffffffe")
	mouse := parseCapBitmap("1f0000 0 0 0 0")
	rel := parseCapBitmap("1943")
	if got := classifyEvdev(nil, kbd, nil, nil); got != evdevKeyboard {
		t.Errorf("keyboard caps: %v", got)
	}
	if got := classifyEvdev(nil, mouse, rel, nil); got != evdevPointer {
		t.Errorf("mouse caps: %v", got)
	}
	if got := classifyEvdev(nil, parseCapBitmap("10000000000000 0"), nil, nil); got != evdevIgnore {
		t.Errorf("power button caps: %v", got)
	}
}

func TestEvdevTranslation(t *testing.T) {
	tr := &evdevTranslator{kind: evdevBoth}
	var got []rawInputEvent
	emit := func(ev rawInputEvent) { got = append(got, ev) }
	t0 := time.Unix(100, 0)
	tr.translate(t0, evKey, keyEsc, 1, emit)
	tr.translate(t0, evKey, keyEsc, 2, emit)
	tr.translate(t0, evKey, keyEsc, 0, emit)
	tr.translate(t0, evKey, 30, 1, emit) // KEY_A press
	tr.translate(t0, evKey, 30, 2, emit) // repeat: nothing new
	tr.translate(t0, evKey, 30, 0, emit) // release: nothing new
	tr.translate(t0, evKey, btnMouseFirst, 1, emit)
	tr.translate(t0, evRel, relX, 5, emit)
	tr.translate(t0.Add(time.Millisecond), evRel, relY, 5, emit) // coalesced
	tr.translate(t0.Add(30*time.Millisecond), evRel, relX, 5, emit)
	tr.translate(t0, evRel, relWheel, -1, emit)
	tr.translate(t0, evKey, 0x14a, 1, emit) // BTN_TOUCH: finger on touchpad = pointer activity (coalesced)
	want := []struct {
		kind    rawInputKind
		repeat  bool
		unknown bool
	}{
		{rawEscapeDown, false, false}, {rawEscapeDown, true, false}, {rawEscapeUp, false, false},
		{rawKeyDown, false, false}, {rawMouseClick, false, true},
		{rawPointerMove, false, false}, {rawPointerMove, false, false}, {rawMouseWheel, false, false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d events %+v, want %d", len(got), got, len(want))
	}
	for i, w := range want {
		if got[i].kind != w.kind || got[i].isRepeat != w.repeat || got[i].pointUnknown != w.unknown || got[i].hasPoint {
			t.Errorf("event %d: %+v, want kind=%v repeat=%v unknown=%v", i, got[i], w.kind, w.repeat, w.unknown)
		}
	}
}

func TestPositionUnknownClickDuringApprovalOnly(t *testing.T) {
	w := newWithRunner(&fakeRunner{}, Options{HeartbeatInterval: 20 * time.Millisecond, HeartbeatTimeout: 500 * time.Millisecond})
	click := rawInputEvent{kind: rawMouseClick, pointUnknown: true}
	if _, fired := w.processRawEvent(click); !fired {
		t.Fatal("a physical click with no approval pending must trigger takeover")
	}
	w.SetApprovalInProgress(5 * time.Second)
	w.SetApprovalWindowRect(domain.Rect{X: 80, Y: 80, Width: 440, Height: 240})
	if _, fired := w.processRawEvent(click); fired {
		t.Fatal("the Approve click (position unknown) must not destroy the pending approval")
	}
	if _, fired := w.processRawEvent(rawInputEvent{kind: rawKeyDown}); !fired {
		t.Fatal("keyboard input stays armed during approval")
	}
	if sig, fired := w.processRawEvent(rawInputEvent{kind: rawEscapeDown}); !fired || sig.Reason != domain.RevokeEscPause {
		t.Fatal("Escape stays armed during approval")
	}
	w.ClearApprovalInProgress()
	if _, fired := w.processRawEvent(click); !fired {
		t.Fatal("after approval, physical clicks trigger takeover again")
	}
}

// fakeEvdevTree builds /dev/input, /sys/class/input and /run/udev/data stand-ins with FIFOs as
// device nodes.
func fakeEvdevTree(t *testing.T, devs map[string]map[string]string) (linuxRunner, map[string]*os.File) {
	t.Helper()
	root := t.TempDir()
	r := linuxRunner{inputDir: filepath.Join(root, "dev"), sysDir: filepath.Join(root, "sys"), udevDir: filepath.Join(root, "udev"), now: time.Now}
	for _, d := range []string{r.inputDir, r.sysDir, r.udevDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writers := map[string]*os.File{}
	minor := 64
	for name, props := range devs {
		path := filepath.Join(r.inputDir, name)
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		// Physical devices hang off a bus in sysfs; names ending in "-virtual" sit under
		// /devices/virtual like uinput devices do.
		devDir := filepath.Join(root, "devices", "platform", name)
		if strings.HasSuffix(props["NAME"], "virtual") {
			devDir = filepath.Join(root, "devices", "virtual", "input", name)
		}
		_ = os.MkdirAll(devDir, 0o755)
		_ = os.MkdirAll(filepath.Join(r.sysDir, name), 0o755)
		_ = os.Symlink(devDir, filepath.Join(r.sysDir, name, "device"))
		dev := "13:" + itoa(minor)
		minor++
		_ = os.WriteFile(filepath.Join(r.sysDir, name, "dev"), []byte(dev+"\n"), 0o644)
		var udev []byte
		for k, v := range props {
			udev = append(udev, []byte("E:"+k+"="+v+"\n")...)
		}
		_ = os.WriteFile(filepath.Join(r.udevDir, "c"+dev), udev, 0o644)
		// Open a read side first so the writer does not block, keep the writer for the test.
		rd, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		wr, err := os.OpenFile(path, os.O_WRONLY, 0)
		_ = rd.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wr.Close() })
		writers[name] = wr
	}
	return r, writers
}

func itoa(n int) string { return string(rune('0'+n/10%10)) + string(rune('0'+n%10)) }

func writeEvent(t *testing.T, f *os.File, typ, code uint16, value int32) {
	t.Helper()
	b := make([]byte, inputEventSize)
	binary.LittleEndian.PutUint16(b[16:], typ)
	binary.LittleEndian.PutUint16(b[18:], code)
	binary.LittleEndian.PutUint32(b[20:], uint32(value))
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxRunnerReadsDevicesAndReportsHealth(t *testing.T) {
	r, wr := fakeEvdevTree(t, map[string]map[string]string{
		"event0": {"ID_INPUT": "1", "ID_INPUT_KEYBOARD": "1"},
		"event1": {"ID_INPUT": "1", "ID_INPUT_TOUCHPAD": "1"},
		"event2": {"ID_INPUT": "1", "ID_INPUT_KEY": "1"}, // power button: ignored
	})
	var mu sync.Mutex
	var events []rawInputEvent
	var statuses []monitorStatus
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx, func(ev rawInputEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, func(st monitorStatus) {
			mu.Lock()
			statuses = append(statuses, st)
			mu.Unlock()
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(statuses)
		mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	writeEvent(t, wr["event0"], evKey, keyEsc, 1)
	writeEvent(t, wr["event1"], evAbs, 0, 100)
	// The power button is not a keyboard: the runner must never open it, so the FIFO has no reader.
	if _, err := wr["event2"].Write(make([]byte, inputEventSize)); err == nil {
		t.Fatal("ignored device event2 was opened by the runner")
	}
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(statuses) == 0 || !statuses[0].LoopAlive || !statuses[0].KeyboardMonitorValid || !statuses[0].PointerMonitorValid || statuses[0].FaultReason != "" {
		t.Fatalf("first status %+v, want healthy keyboard+pointer", statuses)
	}
	kinds := map[rawInputKind]int{}
	for _, ev := range events {
		kinds[ev.kind]++
	}
	if kinds[rawEscapeDown] != 1 || kinds[rawPointerMove] != 1 || kinds[rawKeyDown] != 0 {
		t.Fatalf("events %+v", events)
	}
}

func TestLinuxRunnerFailsClosedWithoutPointer(t *testing.T) {
	r, _ := fakeEvdevTree(t, map[string]map[string]string{"event0": {"ID_INPUT": "1", "ID_INPUT_KEYBOARD": "1"}})
	var last monitorStatus
	err := r.Run(context.Background(), func(rawInputEvent) {}, func(st monitorStatus) { last = st })
	if err == nil || last.FaultReason == "" || last.PointerMonitorValid {
		t.Fatalf("err=%v status=%+v; a machine with no pointing device must not report healthy", err, last)
	}
}

// TestLiveEvdevHealth runs the real runner on this machine's /dev/input for a moment. It only
// reads; DIVE_LIVE_EVDEV=1.
func TestLiveEvdevHealth(t *testing.T) {
	if os.Getenv("DIVE_LIVE_EVDEV") != "1" {
		t.Skip("set DIVE_LIVE_EVDEV=1 to read the live input devices")
	}
	var mu sync.Mutex
	var last monitorStatus
	beats := 0
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	err := newNativeRunner().Run(ctx, func(rawInputEvent) {}, func(st monitorStatus) {
		mu.Lock()
		last = st
		beats++
		mu.Unlock()
	})
	mu.Lock()
	defer mu.Unlock()
	t.Logf("run ended: %v; %d heartbeats; last status %+v", err, beats, last)
	if last.FaultReason != "" || !last.KeyboardMonitorValid || !last.PointerMonitorValid || beats < 3 {
		t.Fatal("watcher did not stay healthy on this machine")
	}
	r := newNativeRunner().(linuxRunner)
	entries, _ := os.ReadDir(r.inputDir)
	for _, e := range entries {
		if k := r.classify(e.Name()); k != evdevIgnore {
			name, _ := os.ReadFile(filepath.Join(r.sysDir, e.Name(), "device", "name"))
			t.Logf("%s: %v (%s)", e.Name(), k, strings.TrimSpace(string(name)))
		}
	}
}

func TestLinuxRunnerVirtualDevicesDoNotCountForHealth(t *testing.T) {
	r, _ := fakeEvdevTree(t, map[string]map[string]string{
		"event0": {"ID_INPUT": "1", "ID_INPUT_KEYBOARD": "1", "NAME": "ydotoold-virtual"},
		"event1": {"ID_INPUT": "1", "ID_INPUT_MOUSE": "1"},
	})
	var last monitorStatus
	err := r.Run(context.Background(), func(rawInputEvent) {}, func(st monitorStatus) { last = st })
	if err == nil || last.KeyboardMonitorValid || last.FaultReason == "" {
		t.Fatalf("err=%v status=%+v; a uinput keyboard alone must not make the watcher healthy", err, last)
	}
}
