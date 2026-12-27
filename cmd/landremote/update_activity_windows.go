package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// A local resident cannot observe another interactive desktop's sessions.
// A disconnected user can still own a running process and a shared state dir.
func singleInteractiveSession() bool {
	var local, count uint32
	var sessions *windows.WTS_SESSION_INFO
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &local) != nil ||
		local == 0 || local != windows.WTSGetActiveConsoleSessionId() ||
		windows.WTSEnumerateSessions(0, 0, 1, &sessions, &count) != nil || sessions == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(sessions)))
	found := false
	for _, session := range unsafe.Slice(sessions, count) {
		if session.SessionID == local {
			found = session.State == windows.WTSActive
		} else if session.SessionID != 0 && session.State != windows.WTSListen &&
			session.State != windows.WTSDown {
			return false
		}
	}
	return found
}
