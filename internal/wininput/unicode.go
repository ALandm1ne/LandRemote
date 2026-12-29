package wininput

import (
	"errors"
	"unicode/utf16"

	"landremote/internal/inputwire"
)

var ErrUncertain = errors.New("uncertain input submission")

const unicodeKey = 0x0004

func UnicodeActions(raw []byte) ([]Action, error) {
	if err := inputwire.ValidateInteractiveTextInput(raw); err != nil {
		return nil, err
	}
	units := utf16.Encode([]rune(string(raw)))
	actions := make([]Action, 0, 2*len(units))
	for _, unit := range units {
		actions = append(actions, Action{Type: keyboard, Scan: unit, Flags: unicodeKey}, Action{Type: keyboard, Scan: unit, Flags: unicodeKey | keyUp})
	}
	clear(units)
	return actions, nil
}
