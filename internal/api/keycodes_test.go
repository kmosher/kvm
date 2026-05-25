package api

import (
	"testing"
)

// These tests cover the pure-logic bits: keycode lookup, modifier
// combinations, and the ASCII → HID mapping. Device I/O is mocked out by
// using package-level functions only.

func TestLookupKey(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    byte
		wantOk  bool
	}{
		{"F12 upper", "F12", 0x45, true},
		{"f12 lower", "f12", 0x45, true},
		{"enter alias return", "return", 0x28, true},
		{"escape alias esc", "esc", 0x29, true},
		{"delete alias del", "del", 0x4c, true},
		{"arrow alias", "arrowup", 0x52, true},
		{"single letter", "a", 0x04, true},
		{"digit", "0", 0x27, true},
		{"unknown returns false", "snorklehausen", 0, false},
		{"empty returns false", "", 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := lookupKey(tc.input)
			if ok != tc.wantOk {
				t.Fatalf("lookupKey(%q) ok=%v want %v", tc.input, ok, tc.wantOk)
			}
			if ok && got != tc.want {
				t.Fatalf("lookupKey(%q) = 0x%02x want 0x%02x", tc.input, got, tc.want)
			}
		})
	}
}

func TestLookupModifiers(t *testing.T) {
	cases := []struct {
		name        string
		input       []string
		wantMod     byte
		wantUnknown int
	}{
		{"empty", nil, 0x00, 0},
		{"ctrl", []string{"ctrl"}, 0x01, 0},
		{"ctrl+alt", []string{"ctrl", "alt"}, 0x05, 0},
		{"ctrl+alt+shift", []string{"ctrl", "alt", "shift"}, 0x07, 0},
		{"case insensitive", []string{"CTRL", "Alt"}, 0x05, 0},
		{"win/cmd alias", []string{"cmd"}, 0x08, 0},
		{"unknown returns it", []string{"ctrl", "snorkel"}, 0x01, 1},
		{"all unknown", []string{"snorkel", "wibble"}, 0x00, 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mod, unknown := lookupModifiers(tc.input)
			if mod != tc.wantMod {
				t.Errorf("modifier bits = 0x%02x want 0x%02x", mod, tc.wantMod)
			}
			if len(unknown) != tc.wantUnknown {
				t.Errorf("unknown count = %d want %d (%v)", len(unknown), tc.wantUnknown, unknown)
			}
		})
	}
}

func TestAsciiToHID(t *testing.T) {
	cases := []struct {
		r         rune
		wantKey   byte
		wantShift bool
		wantOk    bool
	}{
		{'a', 0x04, false, true},
		{'A', 0x04, true, true},
		{'z', 0x1d, false, true},
		{'Z', 0x1d, true, true},
		{'0', 0x27, false, true},
		{'1', 0x1e, false, true},
		{'!', 0x1e, true, true},
		{'@', 0x1f, true, true},
		{' ', 0x2c, false, true},
		{'\n', 0x28, false, true},
		{'\t', 0x2b, false, true},
		{'_', 0x2d, true, true},
		{'+', 0x2e, true, true},
		{'~', 0x35, true, true},
		{'?', 0x38, true, true},
		// Non-ASCII / control codes should fail.
		{'€', 0, false, false},
		{0x01, 0, false, false},
	}

	for _, tc := range cases {
		t.Run(string(tc.r), func(t *testing.T) {
			gotKey, gotShift, gotOk := asciiToHID(tc.r)
			if gotOk != tc.wantOk {
				t.Fatalf("ok = %v want %v", gotOk, tc.wantOk)
			}
			if !gotOk {
				return
			}
			if gotKey != tc.wantKey {
				t.Errorf("key = 0x%02x want 0x%02x", gotKey, tc.wantKey)
			}
			if gotShift != tc.wantShift {
				t.Errorf("shift = %v want %v", gotShift, tc.wantShift)
			}
		})
	}
}

// Sanity: every keycode in the table must be a USB HID Usage ID, all of
// which sit in [0x00, 0xa4]. Catches typos that would push us into the
// modifier or system-control ranges.
func TestKeyCodeValidRange(t *testing.T) {
	for name, code := range keyCodes {
		if code == 0 || code > 0xa4 {
			t.Errorf("key %q has out-of-range usage id 0x%02x", name, code)
		}
	}
}

// Sanity: every modifier bit must be a power of two (single bit).
func TestModifierBitsArePowersOfTwo(t *testing.T) {
	for name, bit := range modifierBits {
		if bit == 0 || (bit&(bit-1)) != 0 {
			t.Errorf("modifier %q has non-power-of-two bit 0x%02x", name, bit)
		}
	}
}
