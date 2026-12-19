package hook

// macOS virtual key codes (Carbon HIToolbox Events.h kVK_* constants).
const (
	darwinVKReturn         uint16 = 36
	darwinVKTab            uint16 = 48
	darwinVKSpace          uint16 = 49
	darwinVKDelete         uint16 = 51 // Backspace
	darwinVKEscape         uint16 = 53
	darwinVKRightCommand   uint16 = 54
	darwinVKCommand        uint16 = 55
	darwinVKShift          uint16 = 56
	darwinVKCapsLock       uint16 = 57
	darwinVKOption         uint16 = 58
	darwinVKControl        uint16 = 59
	darwinVKRightShift     uint16 = 60
	darwinVKRightOption    uint16 = 61
	darwinVKRightControl   uint16 = 62
	darwinVKFunction       uint16 = 63
	darwinVKKeypadDecimal  uint16 = 65
	darwinVKKeypadMultiply uint16 = 67
	darwinVKKeypadPlus     uint16 = 69
	darwinVKKeypadDivide   uint16 = 75
	darwinVKKeypadEnter    uint16 = 76
	darwinVKKeypadMinus    uint16 = 78
	darwinVKKeypad0        uint16 = 82
	darwinVKKeypad1        uint16 = 83
	darwinVKKeypad2        uint16 = 84
	darwinVKKeypad3        uint16 = 85
	darwinVKKeypad4        uint16 = 86
	darwinVKKeypad5        uint16 = 87
	darwinVKKeypad6        uint16 = 88
	darwinVKKeypad7        uint16 = 89
	darwinVKKeypad8        uint16 = 91
	darwinVKKeypad9        uint16 = 92
	darwinVKF5             uint16 = 96
	darwinVKF6             uint16 = 97
	darwinVKF7             uint16 = 98
	darwinVKF3             uint16 = 99
	darwinVKF8             uint16 = 100
	darwinVKF9             uint16 = 101
	darwinVKF11            uint16 = 103
	darwinVKF10            uint16 = 109
	darwinVKF12            uint16 = 111
	darwinVKInsert         uint16 = 114 // Help / Insert
	darwinVKHome           uint16 = 115
	darwinVKPageUp         uint16 = 116
	darwinVKForwardDelete  uint16 = 117
	darwinVKF4             uint16 = 118
	darwinVKEnd            uint16 = 119
	darwinVKF2             uint16 = 120
	darwinVKPageDown       uint16 = 121
	darwinVKF1             uint16 = 122
	darwinVKLeftArrow      uint16 = 123
	darwinVKRightArrow     uint16 = 124
	darwinVKDownArrow      uint16 = 125
	darwinVKUpArrow        uint16 = 126
)

// normalizeDarwinKey normalizes macOS virtual keycodes and gohook key strings
// to match Linux key labels. Returning "" indicates the event should be skipped.
func normalizeDarwinKey(rawcode uint16, key string) string {
	switch rawcode {
	case darwinVKReturn, darwinVKKeypadEnter:
		return "[ENTER]"
	case darwinVKTab:
		return "[TAB]"
	case darwinVKSpace:
		return "[SPACE]"
	case darwinVKDelete:
		return "[BACKSPACE]"
	case darwinVKEscape:
		return "[ESC]"
	case darwinVKInsert:
		return "[INSERT]"
	case darwinVKForwardDelete:
		return "[DELETE]"
	case darwinVKHome:
		return "[HOME]"
	case darwinVKEnd:
		return "[END]"
	case darwinVKPageUp:
		return "[PAGEUP]"
	case darwinVKPageDown:
		return "[PAGEDOWN]"
	case darwinVKLeftArrow:
		return "[LEFT]"
	case darwinVKRightArrow:
		return "[RIGHT]"
	case darwinVKDownArrow:
		return "[DOWN]"
	case darwinVKUpArrow:
		return "[UP]"
	case darwinVKF1:
		return "[F1]"
	case darwinVKF2:
		return "[F2]"
	case darwinVKF3:
		return "[F3]"
	case darwinVKF4:
		return "[F4]"
	case darwinVKF5:
		return "[F5]"
	case darwinVKF6:
		return "[F6]"
	case darwinVKF7:
		return "[F7]"
	case darwinVKF8:
		return "[F8]"
	case darwinVKF9:
		return "[F9]"
	case darwinVKF10:
		return "[F10]"
	case darwinVKF11:
		return "[F11]"
	case darwinVKF12:
		return "[F12]"
	case darwinVKKeypad0:
		return "0"
	case darwinVKKeypad1:
		return "1"
	case darwinVKKeypad2:
		return "2"
	case darwinVKKeypad3:
		return "3"
	case darwinVKKeypad4:
		return "4"
	case darwinVKKeypad5:
		return "5"
	case darwinVKKeypad6:
		return "6"
	case darwinVKKeypad7:
		return "7"
	case darwinVKKeypad8:
		return "8"
	case darwinVKKeypad9:
		return "9"
	case darwinVKKeypadPlus:
		return "+"
	case darwinVKKeypadMinus:
		return "-"
	case darwinVKKeypadMultiply:
		return "*"
	case darwinVKKeypadDivide:
		return "/"
	case darwinVKKeypadDecimal:
		return "."
	case darwinVKRightCommand, darwinVKCommand, darwinVKShift, darwinVKCapsLock,
		darwinVKOption, darwinVKControl, darwinVKRightShift, darwinVKRightOption,
		darwinVKRightControl, darwinVKFunction:
		return ""
	}

	switch key {
	case "\r", "\n":
		return "[ENTER]"
	case "\t":
		return "[TAB]"
	case "\b", "\x7f":
		return "[BACKSPACE]"
	case " ":
		return "[SPACE]"
	case "\x1b":
		return "[ESC]"
	case "":
		return ""
	}

	if len(key) == 1 {
		if key[0] < 32 {
			return ""
		}
		if key[0] >= 'A' && key[0] <= 'Z' {
			return string(key[0] + ('a' - 'A'))
		}
	}

	return key
}
