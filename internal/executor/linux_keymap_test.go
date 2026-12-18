package executor

import (
	"strings"
	"testing"
)

// Release-only recovery in another process (dive-supervisor) relies on these keycodes never moving.
func TestBaseKeycodesAreStable(t *testing.T) {
	for tok, want := range map[string]uint32{
		"shift": 9, "rshift": 10, "ctrl": 11, "alt": 13, "cmd": 15, "super": 15,
		"enter": 17, "tab": 18, "esc": 19, "backspace": 20, "delete": 21, "space": 22,
		"left": 25, "pagedown": 32, "f1": 33, "f12": 44, "a": 45, "z": 70, "0": 71, "9": 80,
		"A": 45, " Ctrl ": 11,
	} {
		if got, _, ok := baseKeycode(tok); !ok || got != want {
			t.Errorf("baseKeycode(%q) = %d, %v; want %d", tok, got, ok, want)
		}
	}
	if _, _, ok := baseKeycode("hyper"); ok {
		t.Error("unknown token must be rejected")
	}
	if _, mod, _ := baseKeycode("ctrl"); mod != modControl {
		t.Errorf("ctrl modifier mask %d", mod)
	}
}

func TestTextKeysyms(t *testing.T) {
	for r, want := range map[rune]string{'A': "U0041", 'é': "U00E9", '€': "U20AC", '\n': "Return", '\t': "Tab", '\x07': "", '\u200b': ""} {
		if got := textKeysymName(r); got != want {
			t.Errorf("textKeysymName(%U) = %q, want %q", r, got, want)
		}
	}
	if _, err := buildKeymaps("bell\x07"); err == nil {
		t.Error("control characters must be rejected")
	}
}

func TestBuildKeymapsSplitsAndReusesBaseKeys(t *testing.T) {
	maps, err := buildKeymaps("hello world 123\n")
	if err != nil || len(maps) != 1 || len(maps[0].chars) != 0 {
		t.Fatalf("plain lowercase text should need only the base keymap: %d maps, %v", len(maps), err)
	}
	var b strings.Builder
	for r := rune(0x4e00); r < 0x4e00+400; r++ {
		b.WriteRune(r)
	}
	maps, err = buildKeymaps(b.String())
	if err != nil || len(maps) != 3 {
		t.Fatalf("400 extra characters: %d keymaps, %v", len(maps), err)
	}
	for _, km := range maps {
		if !strings.Contains(km.text, "key <K9> { [ Shift_L ] };") || !strings.Contains(km.text, "modifier_map Control { <K11>, <K12> };") {
			t.Fatal("every keymap must carry the fixed base layout")
		}
		for _, kc := range km.chars {
			if kc < uint32(xkbFirstKeycode+len(xkbBaseKeys)) || kc > xkbLastKeycode {
				t.Fatalf("text keycode %d outside the free range", kc)
			}
		}
	}
}
