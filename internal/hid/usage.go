// Package hid defines the physical keys carried by LandRemote input records.
// Controller adapters translate layout-independent keys to these usages.
package hid

const KeyboardPage = 0x07

// USB keyboard/keypad usages supported by the host's Set-1 mapping.
const (
	KeyA uint16 = 0x04 + iota
	KeyB
	KeyC
	KeyD
	KeyE
	KeyF
	KeyG
	KeyH
	KeyI
	KeyJ
	KeyK
	KeyL
	KeyM
	KeyN
	KeyO
	KeyP
	KeyQ
	KeyR
	KeyS
	KeyT
	KeyU
	KeyV
	KeyW
	KeyX
	KeyY
	KeyZ
	Key1
	Key2
	Key3
	Key4
	Key5
	Key6
	Key7
	Key8
	Key9
	Key0
	KeyEnter
	KeyEscape
	KeyBackspace
	KeyTab
	KeySpace
	KeyMinus
	KeyEqual
	KeyLeftBracket
	KeyRightBracket
	KeyBackslash
	KeyNonUSHash
	KeySemicolon
	KeyApostrophe
	KeyGrave
	KeyComma
	KeyPeriod
	KeySlash
	KeyCapsLock
	KeyF1
	KeyF2
	KeyF3
	KeyF4
	KeyF5
	KeyF6
	KeyF7
	KeyF8
	KeyF9
	KeyF10
	KeyF11
	KeyF12
	KeyPrintScreen
	KeyScrollLock
	KeyPause
	KeyInsert
	KeyHome
	KeyPageUp
	KeyDelete
	KeyEnd
	KeyPageDown
	KeyRight
	KeyLeft
	KeyDown
	KeyUp
	KeyNumLock
	KeyPadDivide
	KeyPadMultiply
	KeyPadMinus
	KeyPadPlus
	KeyPadEnter
	KeyPad1
	KeyPad2
	KeyPad3
	KeyPad4
	KeyPad5
	KeyPad6
	KeyPad7
	KeyPad8
	KeyPad9
	KeyPad0
	KeyPadDecimal
	KeyNonUSBackslash
	KeyApplication
)

const (
	KeyF13 uint16 = 0x68 + iota
	KeyF14
	KeyF15
	KeyF16
	KeyF17
	KeyF18
	KeyF19
	KeyF20
	KeyF21
	KeyF22
	KeyF23
	KeyF24
)

const (
	KeyMute           uint16 = 0x7f
	KeyVolumeUp       uint16 = 0x80
	KeyVolumeDown     uint16 = 0x81
	KeyPadComma       uint16 = 0x85
	KeyInternational1 uint16 = 0x87 // Ro
	KeyInternational2 uint16 = 0x88 // Katakana/Hiragana
	KeyInternational3 uint16 = 0x89 // Yen
	KeyInternational4 uint16 = 0x8a // Henkan
	KeyInternational5 uint16 = 0x8b // Muhenkan
)

const (
	KeyLeftCtrl uint16 = 0xe0 + iota
	KeyLeftShift
	KeyLeftAlt
	KeyLeftGUI
	KeyRightCtrl
	KeyRightShift
	KeyRightAlt
	KeyRightGUI
)

// Private input-wire aliases for consumer keys. Never interpret these
// byte values as usages supplied by a page 0x07 hardware keyboard.
const (
	BrowserBack uint16 = 0xe8 + iota
	BrowserForward
	BrowserRefresh
	BrowserStop
	BrowserSearch
	BrowserFavorites
	BrowserHome
	MediaNext
	MediaPrevious
	MediaStop
	MediaPlayPause
	LaunchMail
	LaunchMedia
	LaunchApp1
	LaunchApp2
)

func KeyboardUsage(u uint16) bool {
	return u >= KeyA && u <= KeyApplication ||
		u >= KeyF13 && u <= KeyF24 ||
		u >= KeyMute && u <= KeyVolumeDown || u == KeyPadComma ||
		u >= KeyInternational1 && u <= KeyInternational5 ||
		u >= KeyLeftCtrl && u <= KeyRightGUI
}

func ValidUsage(u uint16) bool {
	return KeyboardUsage(u) || u >= BrowserBack && u <= LaunchApp2
}

type Modifiers uint8

const (
	ModLeftCtrl Modifiers = 1 << iota
	ModLeftShift
	ModLeftAlt
	ModLeftGUI
	ModRightCtrl
	ModRightShift
	ModRightAlt
	ModRightGUI
)

// Modifier returns a single bit for a sided modifier and zero otherwise.
func Modifier(u uint16) Modifiers {
	if u < KeyLeftCtrl || u > KeyRightGUI {
		return 0
	}
	return 1 << (u - KeyLeftCtrl)
}

type LockMask uint8

const (
	LockCaps LockMask = 1 << iota
	LockNum
	LockScroll
)

func (m LockMask) Valid() bool { return m & ^(LockCaps|LockNum|LockScroll) == 0 }

// Lock returns the snapshot bit for a lock usage. Raw lock edges must
// be suppressed, and an unknown snapshot must not be sent as zero.
func Lock(u uint16) LockMask {
	switch u {
	case KeyCapsLock:
		return LockCaps
	case KeyNumLock:
		return LockNum
	case KeyScrollLock:
		return LockScroll
	}
	return 0
}
