package winclipboard

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestPublicationNativeFailure(t *testing.T) {
	for _, test := range []struct {
		hr, current windows.Handle
		want        InstallOutcome
	}{
		{windows.CLIPBRD_E_CANT_OPEN, windows.S_FALSE, InstallUnchanged},
		{windows.CLIPBRD_E_CANT_CLOSE, windows.S_OK, InstallPartial},
		{windows.CLIPBRD_E_CANT_SET, windows.S_FALSE, InstallUnknown},
		{windows.CLIPBRD_E_CANT_EMPTY, windows.E_FAIL, InstallUnknown},
		{0x80070490, windows.S_FALSE, InstallUnknown},
	} {
		checked := false
		got := failedPublication(uint32(test.hr), func() uint32 {
			checked = true
			return uint32(test.current)
		})
		if got != test.want || checked != (test.want != InstallUnchanged) {
			t.Fatalf("HRESULT %#x, current %#x, outcome %v, checked %t", test.hr, test.current, got, checked)
		}
	}
}
