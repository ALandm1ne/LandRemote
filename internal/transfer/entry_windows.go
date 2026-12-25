package transfer

import (
	"errors"

	"golang.org/x/sys/windows"
)

func inaccessibleEntry(err error) bool {
	var code windows.Errno
	if errors.As(err, &code) {
		switch code {
		case windows.ERROR_ACCESS_DENIED, windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION,
			windows.ERROR_CANT_ACCESS_FILE, windows.ERROR_PRIVILEGE_NOT_HELD:
			return true
		}
	}
	return false
}
