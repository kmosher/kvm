// USB HID Usage IDs for the standard keyboard page (0x07) plus an
// ASCII → keycode mapping used by the /api/v1/text helper. The keycodes
// match the JetKVM web UI's table; if upstream renames any, this file is
// independent.

package api

import "strings"

// keyCodes maps human key names (case-insensitive) to HID Usage IDs.
var keyCodes = map[string]byte{
	// Letters
	"a": 0x04, "b": 0x05, "c": 0x06, "d": 0x07, "e": 0x08, "f": 0x09,
	"g": 0x0a, "h": 0x0b, "i": 0x0c, "j": 0x0d, "k": 0x0e, "l": 0x0f,
	"m": 0x10, "n": 0x11, "o": 0x12, "p": 0x13, "q": 0x14, "r": 0x15,
	"s": 0x16, "t": 0x17, "u": 0x18, "v": 0x19, "w": 0x1a, "x": 0x1b,
	"y": 0x1c, "z": 0x1d,

	// Digits (top row)
	"1": 0x1e, "2": 0x1f, "3": 0x20, "4": 0x21, "5": 0x22,
	"6": 0x23, "7": 0x24, "8": 0x25, "9": 0x26, "0": 0x27,

	// Whitespace / control
	"enter": 0x28, "return": 0x28,
	"esc": 0x29, "escape": 0x29,
	"backspace": 0x2a,
	"tab":       0x2b,
	"space":     0x2c, " ": 0x2c,

	// Punctuation (US layout)
	"-":         0x2d, "minus": 0x2d,
	"=":         0x2e, "equal": 0x2e, "equals": 0x2e,
	"[":         0x2f, "leftbracket": 0x2f,
	"]":         0x30, "rightbracket": 0x30,
	"\\":        0x31, "backslash": 0x31,
	";":         0x33, "semicolon": 0x33,
	"'":         0x34, "quote": 0x34, "apostrophe": 0x34,
	"`":         0x35, "grave": 0x35, "backtick": 0x35,
	",":         0x36, "comma": 0x36,
	".":         0x37, "period": 0x37, "dot": 0x37,
	"/":         0x38, "slash": 0x38,

	// Function keys
	"f1": 0x3a, "f2": 0x3b, "f3": 0x3c, "f4": 0x3d,
	"f5": 0x3e, "f6": 0x3f, "f7": 0x40, "f8": 0x41,
	"f9": 0x42, "f10": 0x43, "f11": 0x44, "f12": 0x45,

	// Navigation
	"printscreen": 0x46, "scrolllock": 0x47, "pause": 0x48,
	"insert": 0x49, "home": 0x4a, "pageup": 0x4b,
	"delete": 0x4c, "del": 0x4c, "end": 0x4d, "pagedown": 0x4e,
	"right": 0x4f, "left": 0x50, "down": 0x51, "up": 0x52,
	"arrowright": 0x4f, "arrowleft": 0x50, "arrowdown": 0x51, "arrowup": 0x52,
}

// modifierBits maps human modifier names to USB HID modifier byte bits.
// Multiple modifiers OR together — e.g. ctrl+alt is 0x01 | 0x04 = 0x05.
var modifierBits = map[string]byte{
	"ctrl":  0x01, "leftctrl": 0x01, "lctrl": 0x01, "control": 0x01,
	"shift": 0x02, "leftshift": 0x02, "lshift": 0x02,
	"alt":   0x04, "leftalt": 0x04, "lalt": 0x04,
	"meta":  0x08, "leftmeta": 0x08, "super": 0x08, "win": 0x08, "cmd": 0x08,
	"rightctrl":  0x10, "rctrl": 0x10,
	"rightshift": 0x20, "rshift": 0x20,
	"rightalt":   0x40, "ralt": 0x40, "altgr": 0x40,
	"rightmeta":  0x80, "rmeta": 0x80,
}

func lookupKey(name string) (byte, bool) {
	code, ok := keyCodes[strings.ToLower(name)]
	return code, ok
}

func lookupModifiers(names []string) (byte, []string) {
	var mod byte
	var unknown []string
	for _, n := range names {
		b, ok := modifierBits[strings.ToLower(n)]
		if !ok {
			unknown = append(unknown, n)
			continue
		}
		mod |= b
	}
	return mod, unknown
}

// asciiToHID maps a single ASCII printable rune to (keycode, shifted).
// Returns ok=false for characters that aren't typeable on a US layout
// (control codes, non-ASCII, etc.). Used by POST /api/v1/text.
func asciiToHID(r rune) (key byte, shift bool, ok bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return byte(0x04 + (r - 'a')), false, true
	case r >= 'A' && r <= 'Z':
		return byte(0x04 + (r - 'A')), true, true
	case r >= '1' && r <= '9':
		return byte(0x1e + (r - '1')), false, true
	case r == '0':
		return 0x27, false, true
	}
	// US-layout punctuation. The shifted forms produce the second char on
	// the same physical key (e.g. shift+1 = '!').
	switch r {
	case ' ':
		return 0x2c, false, true
	case '\n':
		return 0x28, false, true
	case '\t':
		return 0x2b, false, true
	case '!':
		return 0x1e, true, true
	case '@':
		return 0x1f, true, true
	case '#':
		return 0x20, true, true
	case '$':
		return 0x21, true, true
	case '%':
		return 0x22, true, true
	case '^':
		return 0x23, true, true
	case '&':
		return 0x24, true, true
	case '*':
		return 0x25, true, true
	case '(':
		return 0x26, true, true
	case ')':
		return 0x27, true, true
	case '-':
		return 0x2d, false, true
	case '_':
		return 0x2d, true, true
	case '=':
		return 0x2e, false, true
	case '+':
		return 0x2e, true, true
	case '[':
		return 0x2f, false, true
	case '{':
		return 0x2f, true, true
	case ']':
		return 0x30, false, true
	case '}':
		return 0x30, true, true
	case '\\':
		return 0x31, false, true
	case '|':
		return 0x31, true, true
	case ';':
		return 0x33, false, true
	case ':':
		return 0x33, true, true
	case '\'':
		return 0x34, false, true
	case '"':
		return 0x34, true, true
	case '`':
		return 0x35, false, true
	case '~':
		return 0x35, true, true
	case ',':
		return 0x36, false, true
	case '<':
		return 0x36, true, true
	case '.':
		return 0x37, false, true
	case '>':
		return 0x37, true, true
	case '/':
		return 0x38, false, true
	case '?':
		return 0x38, true, true
	}
	return 0, false, false
}
