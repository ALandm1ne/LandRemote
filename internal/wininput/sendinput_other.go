//go:build !windows

package wininput

import "landremote/internal/hostaccess"

func NewSendInput() *SendInputDevice { return NewSendInputWithSubmit(nil) }
func NewAuthorizedDesktopSendInput(func() hostaccess.Desktop) *SendInputDevice {
	return NewSendInputWithSubmit(nil)
}
