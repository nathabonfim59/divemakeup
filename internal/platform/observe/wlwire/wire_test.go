//go:build linux

package wlwire

import (
	"encoding/binary"
	"testing"
)

func TestStringEncodingRoundTrip(t *testing.T) {
	for _, s := range []string{"", "a", "wl_output", "zwlr_screencopy_manager_v1"} {
		a := (&Args{}).Str(s).U32(7)
		if len(a.Bytes())%4 != 0 {
			t.Fatalf("%q: payload not 4-aligned (%d)", s, len(a.Bytes()))
		}
		r := NewReader(a.Bytes())
		if got := r.Str(); got != s {
			t.Errorf("str round trip: got %q want %q", got, s)
		}
		if v := r.U32(); v != 7 || r.Err() != nil {
			t.Errorf("%q: trailing u32 = %d err=%v", s, v, r.Err())
		}
	}
}

func TestFixedEncoding(t *testing.T) {
	for in, want := range map[float64]int32{0: 0, 1: 256, -1.5: -384, 15: 3840, 0.5: 128} {
		r := NewReader((&Args{}).Fixed(in).Bytes())
		if got := r.I32(); got != want {
			t.Errorf("Fixed(%v) = %d, want %d", in, got, want)
		}
	}
}

func TestParse(t *testing.T) {
	msg := Encode(5, 3, (&Args{}).U32(42).Bytes())
	two := append(append([]byte{}, msg...), msg[:6]...) // one full message + a partial one
	m, rest, ok, err := Parse(two)
	if err != nil || !ok || m.Obj != 5 || m.Opcode != 3 || binary.LittleEndian.Uint32(m.Args) != 42 {
		t.Fatalf("got %+v ok=%v err=%v", m, ok, err)
	}
	if _, _, ok, err := Parse(rest); ok || err != nil {
		t.Fatalf("partial message should wait for more bytes: ok=%v err=%v", ok, err)
	}
	bad := Encode(1, 0, nil)
	binary.LittleEndian.PutUint32(bad[4:], 3<<16) // size 3: invalid
	if _, _, _, err := Parse(bad); err == nil {
		t.Fatal("invalid size must be rejected")
	}
}
