package input

import "landremote/internal/hid"

type GameKeyAction uint8

const (
	KeyConsumed GameKeyAction = iota // repeat or local chord release
	KeyForward
	KeyLocal // pass to the existing local shortcut or system handler
	KeyEscapeGame
	KeyToggleGame
)

// GameKeys is a viewer-side hook owned by the serial keyboard reader. Start
// a new hook with physical keys up. Release must synchronously stop local
// production, discard pending motion and release capture before any I/O.
type GameKeys struct {
	Release func()
	mods    hid.Modifiers
	down    [256]GameKeyAction
	stopped bool
}

// Filter runs before forwarding. altGr identifies a layout's synthesized
// Ctrl+Alt combination. An ordinary Escape remains a remote game key.
func (k *GameKeys) Filter(e Event, altGr bool) GameKeyAction {
	if e.Kind != Key || !ValidGameEdge(e) || k.Release == nil {
		return KeyConsumed
	}
	action := k.down[e.Code]
	bit := hid.Modifier(e.Code)
	if !e.Down {
		k.mods &^= bit
		k.down[e.Code] = KeyConsumed
		if action == KeyLocal || action == KeyForward && !k.stopped {
			return action
		}
		return KeyConsumed
	}
	if action != KeyConsumed {
		if action == KeyLocal {
			return KeyLocal
		}
		return KeyConsumed
	}
	if k.stopped {
		k.down[e.Code] = KeyLocal
		return KeyLocal
	}
	k.mods |= bit
	ctrl := k.mods&(hid.ModLeftCtrl|hid.ModRightCtrl) != 0
	alt := k.mods&(hid.ModLeftAlt|hid.ModRightAlt) != 0
	shift := k.mods&(hid.ModLeftShift|hid.ModRightShift) != 0
	action = KeyForward
	switch {
	case e.Code == hid.KeyLeftGUI || e.Code == hid.KeyRightGUI || e.Code == hid.KeyTab && alt:
		action = KeyLocal
	case ctrl && alt && !altGr && shift:
		switch e.Code {
		case hid.KeyEscape:
			action = KeyEscapeGame
		case hid.KeyM:
			action = KeyToggleGame
		}
	case ctrl && alt && !altGr:
		switch e.Code {
		case hid.KeyEnd:
			action = KeyLocal // release before dispatching existing SAS policy
		case hid.KeyM, hid.KeyF, hid.KeyEqual, hid.KeyMinus, hid.Key0, hid.KeyPadPlus, hid.KeyPadMinus:
			k.down[e.Code] = KeyLocal
			return KeyLocal
		}
	}
	k.down[e.Code] = action
	if action != KeyForward {
		k.stopped = true
		k.Release()
	}
	return action
}
