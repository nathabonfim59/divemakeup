package executor

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// XKB keymaps for the Linux Wayland virtual keyboard (zwp_virtual_keyboard_v1).
//
// A virtual keyboard sends evdev keycodes interpreted through a keymap the client uploads. Dive
// uploads its own: a fixed base layout (modifiers, named keys, a-z, 0-9) whose keycodes never move,
// so a key held in one action (or by a crashed broker) can always be released by keycode, plus
// one keycode per extra character for text typing, each on level 1, so typing never depends on
// the user's layout or on Shift. Characters beyond the free keycodes go out in later keymaps.

const (
	xkbFirstKeycode = 9 // evdev code 1; xkb keycode 8 (evdev 0, KEY_RESERVED) is never used
	xkbLastKeycode  = 255
	evdevOffset     = 8
)

// Real modifier masks as the virtual keyboard's modifiers request expects them.
const (
	modShift   uint32 = 1 << 0
	modControl uint32 = 1 << 2
	modMod1    uint32 = 1 << 3 // Alt
	modMod4    uint32 = 1 << 6 // Super
)

type xkbBaseKey struct {
	keysym string
	mod    uint32 // modifier mask the key sets while held, 0 for ordinary keys
	modMap string // xkb modifier_map name
}

// xkbBaseKeys is the fixed base layout, in keycode order. Never reorder or remove entries:
// release-only recovery in another process relies on these keycodes staying put.
var xkbBaseKeys = func() []xkbBaseKey {
	keys := []xkbBaseKey{
		{"Shift_L", modShift, "Shift"}, {"Shift_R", modShift, "Shift"},
		{"Control_L", modControl, "Control"}, {"Control_R", modControl, "Control"},
		{"Alt_L", modMod1, "Mod1"}, {"Alt_R", modMod1, "Mod1"},
		{"Super_L", modMod4, "Mod4"}, {"Super_R", modMod4, "Mod4"},
		{"Return", 0, ""}, {"Tab", 0, ""}, {"Escape", 0, ""}, {"BackSpace", 0, ""}, {"Delete", 0, ""},
		{"space", 0, ""}, {"Caps_Lock", 0, ""}, {"Insert", 0, ""},
		{"Left", 0, ""}, {"Up", 0, ""}, {"Right", 0, ""}, {"Down", 0, ""},
		{"Home", 0, ""}, {"End", 0, ""}, {"Prior", 0, ""}, {"Next", 0, ""},
	}
	for i := 1; i <= 12; i++ {
		keys = append(keys, xkbBaseKey{keysym: fmt.Sprintf("F%d", i)})
	}
	for c := 'a'; c <= 'z'; c++ {
		keys = append(keys, xkbBaseKey{keysym: string(c)})
	}
	for c := '0'; c <= '9'; c++ {
		keys = append(keys, xkbBaseKey{keysym: string(c)})
	}
	return keys
}()

// xkbTokenKeysym maps Dive key tokens (the same vocabulary as the macOS and Windows executors)
// to base-layout keysyms.
var xkbTokenKeysym = map[string]string{
	"backspace": "BackSpace", "tab": "Tab", "enter": "Return", "return": "Return",
	"shift": "Shift_L", "lshift": "Shift_L", "shiftleft": "Shift_L", "rshift": "Shift_R", "shiftright": "Shift_R",
	"ctrl": "Control_L", "control": "Control_L", "lctrl": "Control_L", "controlleft": "Control_L",
	"rctrl": "Control_R", "controlright": "Control_R",
	"alt": "Alt_L", "option": "Alt_L", "lalt": "Alt_L", "altleft": "Alt_L", "ralt": "Alt_R", "altright": "Alt_R",
	"capslock": "Caps_Lock", "escape": "Escape", "esc": "Escape", "space": "space", "insert": "Insert",
	"pageup": "Prior", "pagedown": "Next", "end": "End", "home": "Home",
	"left": "Left", "up": "Up", "right": "Right", "down": "Down",
	"delete": "Delete", "del": "Delete",
	"cmd": "Super_L", "command": "Super_L", "meta": "Super_L", "super": "Super_L", "win": "Super_L",
	"lcmd": "Super_L", "metaleft": "Super_L", "rcmd": "Super_R", "metaright": "Super_R",
}

func init() {
	for i := 1; i <= 12; i++ {
		xkbTokenKeysym[fmt.Sprintf("f%d", i)] = fmt.Sprintf("F%d", i)
	}
}

// baseKeycode returns the fixed xkb keycode and modifier mask for a key token.
func baseKeycode(token string) (keycode uint32, mod uint32, ok bool) {
	t := strings.ToLower(strings.TrimSpace(token))
	sym, found := xkbTokenKeysym[t]
	if !found {
		if len(t) == 1 && ((t[0] >= 'a' && t[0] <= 'z') || (t[0] >= '0' && t[0] <= '9')) {
			sym = t
		} else {
			return 0, 0, false
		}
	}
	for i, k := range xkbBaseKeys {
		if k.keysym == sym {
			return uint32(xkbFirstKeycode + i), k.mod, true
		}
	}
	return 0, 0, false
}

// textKeysymName names the keysym for one typed character, or "" if it cannot be typed.
func textKeysymName(r rune) string {
	switch r {
	case '\n', '\r':
		return "Return"
	case '\t':
		return "Tab"
	}
	if !unicode.IsPrint(r) {
		return ""
	}
	// xkbcommon resolves Uxxxx names to the Latin-1 keysym below 0x100 and to 0x1000000+cp above.
	return fmt.Sprintf("U%04X", r)
}

// baseRuneKeycode returns the base-layout keycode that types r unshifted, if there is one.
func baseRuneKeycode(r rune) (uint32, bool) {
	switch {
	case r == '\n' || r == '\r':
		kc, _, ok := baseKeycode("return")
		return kc, ok
	case r == '\t':
		kc, _, ok := baseKeycode("tab")
		return kc, ok
	case r == ' ':
		kc, _, ok := baseKeycode("space")
		return kc, ok
	case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
		kc, _, ok := baseKeycode(string(r))
		return kc, ok
	}
	return 0, false
}

// xkbKeymap is one uploadable keymap and the keycodes of the characters it carries.
type xkbKeymap struct {
	text  string
	chars map[rune]uint32
}

// buildKeymaps lays out the base keys plus the distinct characters of text, splitting across as
// many keymaps as the free keycodes require. Characters are assigned in first-use order.
func buildKeymaps(text string) ([]xkbKeymap, error) {
	var order []rune
	seen := map[rune]bool{}
	for _, r := range text {
		if textKeysymName(r) == "" {
			return nil, fmt.Errorf("executor: character %U cannot be typed", r)
		}
		if _, base := baseRuneKeycode(r); base {
			continue
		}
		if !seen[r] {
			seen[r] = true
			order = append(order, r)
		}
	}
	free := xkbLastKeycode - (xkbFirstKeycode + len(xkbBaseKeys)) + 1
	var maps []xkbKeymap
	for len(order) > 0 || len(maps) == 0 {
		n := min(len(order), free)
		maps = append(maps, renderKeymap(order[:n]))
		order = order[n:]
	}
	return maps, nil
}

func renderKeymap(chars []rune) xkbKeymap {
	var b strings.Builder
	last := xkbFirstKeycode + len(xkbBaseKeys) + len(chars) - 1
	b.WriteString("xkb_keymap {\n")
	fmt.Fprintf(&b, "xkb_keycodes \"dive\" {\n minimum = %d;\n maximum = %d;\n", xkbFirstKeycode-1, max(last, xkbFirstKeycode))
	for kc := xkbFirstKeycode; kc <= last; kc++ {
		fmt.Fprintf(&b, " <K%d> = %d;\n", kc, kc)
	}
	b.WriteString("};\n")
	b.WriteString("xkb_types \"dive\" { include \"complete\" };\n")
	b.WriteString("xkb_compatibility \"dive\" { include \"complete\" };\n")
	b.WriteString("xkb_symbols \"dive\" {\n")
	mods := map[string][]string{}
	for i, k := range xkbBaseKeys {
		kc := xkbFirstKeycode + i
		fmt.Fprintf(&b, " key <K%d> { [ %s ] };\n", kc, k.keysym)
		if k.modMap != "" {
			mods[k.modMap] = append(mods[k.modMap], fmt.Sprintf("<K%d>", kc))
		}
	}
	km := xkbKeymap{chars: map[rune]uint32{}}
	for i, r := range chars {
		kc := xkbFirstKeycode + len(xkbBaseKeys) + i
		fmt.Fprintf(&b, " key <K%d> { [ %s ] };\n", kc, textKeysymName(r))
		km.chars[r] = uint32(kc)
	}
	names := make([]string, 0, len(mods))
	for n := range mods {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(&b, " modifier_map %s { %s };\n", n, strings.Join(mods[n], ", "))
	}
	b.WriteString("};\n};\n")
	km.text = b.String()
	return km
}
