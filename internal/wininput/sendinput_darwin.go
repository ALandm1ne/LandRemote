package wininput

import (
	"errors"
	"landremote/internal/hostaccess"
)

// Controller-only builds never inject input into the local desktop.
func NewSendInput() *SendInputDevice {
	return NewSendInputWithSubmit(func([]Action) error { return errors.New("no local input injection on macOS") })
}
func NewAuthorizedDesktopSendInput(func() hostaccess.Desktop) *SendInputDevice { return NewSendInput() }
