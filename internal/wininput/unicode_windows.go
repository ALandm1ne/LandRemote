package wininput

import (
	"landremote/internal/input"
	"runtime"
	"unsafe"
)

func SendUnicode(raw []byte, match func() bool) error {
	send := user32.NewProc("SendInput")
	return submitUnicode(raw, match, func(records []nativeInput) uintptr {
		count, _, _ := send.Call(uintptr(len(records)), uintptr(unsafe.Pointer(&records[0])), unsafe.Sizeof(records[0]))
		runtime.KeepAlive(records)
		return count
	})
}
func submitUnicode(raw []byte, match func() bool, submit func([]nativeInput) uintptr) error {
	actions, err := UnicodeActions(raw)
	if err != nil {
		return err
	}
	defer clear(actions)
	records := nativeRecords(actions)
	defer clear(records)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if match == nil || !match() {
		return input.ErrPaused
	}
	n := submit(records)
	if !match() || n != uintptr(len(records)) {
		return ErrUncertain
	}
	return nil
}
