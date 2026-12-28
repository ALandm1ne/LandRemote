package main

import (
	"golang.org/x/sys/windows"
	"unsafe"
)

// No LOCAL_MACHINE or UI flags. Only the current Windows user may decrypt.
func protectSignalSecret(raw []byte, decrypt bool) ([]byte, error) {
	return protectDPAPI(raw, decrypt, windows.CRYPTPROTECT_UI_FORBIDDEN)
}

// Machine-scoped DPAPI for shared state-dir signal/TURN secrets so both the
// built-in SYSTEM service worker and the interactive user probe can decrypt.
func protectMachineSignalSecret(raw []byte) ([]byte, error) {
	return protectDPAPI(raw, false, windows.CRYPTPROTECT_UI_FORBIDDEN|windows.CRYPTPROTECT_LOCAL_MACHINE)
}

func protectDPAPI(raw []byte, decrypt bool, flags uint32) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errSignalSecret
	}
	in := windows.DataBlob{Size: uint32(len(raw)), Data: &raw[0]}
	var out windows.DataBlob
	var err error
	if decrypt {
		err = windows.CryptUnprotectData(&in, nil, nil, 0, nil, flags, &out)
	} else {
		err = windows.CryptProtectData(&in, nil, nil, 0, nil, flags, &out)
	}
	if err != nil {
		return nil, errSignalSecret
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	data := unsafe.Slice(out.Data, out.Size)
	defer clear(data)
	return append([]byte(nil), data...), nil
}
