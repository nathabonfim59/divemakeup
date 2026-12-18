//go:build linux

package executor

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
)

// TestLiveWaylandInput drives a real compositor. It moves the pointer, clicks and types into
// whatever has focus, so it only runs with DIVE_LIVE_INPUT=1 (used in a throwaway headless sway
// with wev focused).
func TestLiveWaylandInput(t *testing.T) {
	if os.Getenv("DIVE_LIVE_INPUT") != "1" {
		t.Skip("set DIVE_LIVE_INPUT=1 to inject input into the live compositor")
	}
	e := newNativeExecutor(Options{}).(*linuxExecutor)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	steps := []domain.Action{
		{Kind: domain.ActionMove, TargetPoint: domain.Point{X: 640, Y: 360}, Speed: domain.SpeedFast},
		{Kind: domain.ActionClick, TargetPoint: domain.Point{X: 321, Y: 123}, Speed: domain.SpeedFast},
		{Kind: domain.ActionText, Text: "Hi é€\n"},
		{Kind: domain.ActionHotkey, Keys: []string{"ctrl", "a"}},
		{Kind: domain.ActionScroll, TargetPoint: domain.Point{X: 400, Y: 300}, DeltaY: 2},
		{Kind: domain.ActionRightClick, TargetPoint: domain.Point{X: 500, Y: 400}},
	}
	for _, a := range steps {
		out, err := e.Execute(ctx, a)
		t.Logf("%s -> %v %v", a.Kind, out, err)
		if err != nil || out != domain.OutcomeSubmitted {
			t.Fatalf("%s failed: %v %v", a.Kind, out, err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if err := e.ReleaseKey("shift"); err != nil {
		t.Fatalf("ReleaseKey: %v", err)
	}
	if err := e.ReleaseButton("left"); err != nil {
		t.Fatalf("ReleaseButton: %v", err)
	}
}

// TestLiveVirtualDevicesAccepted creates Dive's virtual pointer and keyboard (with its keymap) on
// the live compositor and confirms with a roundtrip, without sending any input. DIVE_LIVE_SESSION=1.
func TestLiveVirtualDevicesAccepted(t *testing.T) {
	if os.Getenv("DIVE_LIVE_SESSION") != "1" {
		t.Skip("set DIVE_LIVE_SESSION=1 to create virtual devices on the live compositor")
	}
	e := newNativeExecutor(Options{}).(*linuxExecutor)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.session(ctx); err != nil {
		t.Fatalf("session: %v", err)
	}
	for _, o := range e.outputs {
		t.Logf("output %s logical %d,%d %dx%d", o.name, o.x, o.y, o.w, o.h)
		if _, _, _, _, _, err := e.pointerFor(domain.Point{X: float64(o.x) + 1, Y: float64(o.y) + 1}); err != nil {
			t.Fatalf("pointer for %s: %v", o.name, err)
		}
	}
	if err := e.conn.Roundtrip(e.handleEvent); err != nil {
		t.Fatalf("compositor rejected Dive's virtual devices: %v", err)
	}
	t.Logf("virtual pointer v%d per output and virtual keyboard with Dive keymap accepted", e.vpVersion)
	e.reset()
}
