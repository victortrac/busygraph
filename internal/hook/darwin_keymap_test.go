package hook

import "testing"

func TestNormalizeDarwinKey(t *testing.T) {
	// Uppercase ASCII letters normalize to lowercase.
	for ch := byte('A'); ch <= 'Z'; ch++ {
		want := string(ch + ('a' - 'A'))
		if got := normalizeDarwinKey(0, string(ch)); got != want {
			t.Fatalf("normalizeDarwinKey(0, %q) = %q, want %q", string(ch), got, want)
		}
	}

	// Lowercase and punctuation pass through unchanged.
	for _, k := range []string{"a", "z", "0", "9", "-", "=", "[", "]", ";", "'", "`", "\\", ",", ".", "/"} {
		if got := normalizeDarwinKey(0, k); got != k {
			t.Fatalf("normalizeDarwinKey(0, %q) = %q, want %q", k, got, k)
		}
	}

	// Special keys via macOS virtual rawcode match Linux keycodeMap labels.
	specialCases := []struct {
		rawcode uint16
		rawKey  string
		want    string
	}{
		{123, "\x10", "[LEFT]"},
		{124, "\x10", "[RIGHT]"},
		{125, "\x10", "[DOWN]"},
		{126, "\x10", "[UP]"},
		{117, "\x7f", "[DELETE]"},
		{115, "\x10", "[HOME]"},
		{119, "\x10", "[END]"},
		{116, "\x10", "[PAGEUP]"},
		{121, "\x10", "[PAGEDOWN]"},
		{114, "\x10", "[INSERT]"},
		{122, "\x10", "[F1]"},
		{120, "\x10", "[F2]"},
		{99, "\x10", "[F3]"},
		{118, "\x10", "[F4]"},
		{96, "\x10", "[F5]"},
		{97, "\x10", "[F6]"},
		{98, "\x10", "[F7]"},
		{100, "\x10", "[F8]"},
		{101, "\x10", "[F9]"},
		{109, "\x10", "[F10]"},
		{103, "\x10", "[F11]"},
		{111, "\x10", "[F12]"},
		{36, "\r", "[ENTER]"},
		{76, "\x03", "[ENTER]"},
		{48, "\t", "[TAB]"},
		{49, " ", "[SPACE]"},
		{51, "\b", "[BACKSPACE]"},
		{53, "\x1b", "[ESC]"},
		// Modifiers and control chars are ignored.
		{55, "7", ""},
		{56, "8", ""},
		{58, ":", ""},
		{59, ";", ""},
		{0, "\x01", ""},
		{0, "", ""},
	}
	for _, tc := range specialCases {
		if got := normalizeDarwinKey(tc.rawcode, tc.rawKey); got != tc.want {
			t.Fatalf("normalizeDarwinKey(%d, %q) = %q, want %q", tc.rawcode, tc.rawKey, got, tc.want)
		}
	}
}
