package transfer

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestDirListWindowsChildErrors(t *testing.T) {
	for _, code := range []windows.Errno{windows.ERROR_ACCESS_DENIED, windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION, windows.ERROR_CANT_ACCESS_FILE, windows.ERROR_PRIVILEGE_NOT_HELD} {
		checkDirListChildError(t, code, true)
	}
	checkDirListChildError(t, windows.ERROR_CRC, false)
}
