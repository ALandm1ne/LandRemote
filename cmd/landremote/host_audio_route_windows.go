//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func acquireAudioMutex(suffix string) (audioRouteMutex, error) {
	name, err := windows.UTF16PtrFromString(audioMutexPrefix + suffix)
	if err != nil {
		return 0, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	sid := user.User.Sid
	if sid == nil || !sid.IsValid() {
		return 0, windows.ERROR_INVALID_SID
	}
	acl := "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	if !sid.IsWellKnown(windows.WinLocalSystemSid) {
		acl += "(A;;GA;;;" + sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateMutexEx(&sa, name, 0, windows.SYNCHRONIZE)
	if err != nil {
		// ERROR_ALREADY_EXISTS also returns an open handle. Keeping it
		// would keep the name reserved past the real owner's shutdown.
		audioRouteMutex(h).close()
		return 0, err
	}
	return audioRouteMutex(h), nil
}

func (m audioRouteMutex) close() {
	if m != 0 {
		windows.CloseHandle(windows.Handle(m))
	}
}
