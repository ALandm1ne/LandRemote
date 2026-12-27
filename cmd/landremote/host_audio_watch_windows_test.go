package main

import (
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestHostAudioConsoleTopology(t *testing.T) {
	active := windows.WTS_SESSION_INFO{SessionID: 3, State: windows.WTSActive}
	ordinary := []windows.WTS_SESSION_INFO{
		{SessionID: 0, State: windows.WTSDisconnected}, active,
		{SessionID: 65536, State: windows.WTSListen},
	}
	if !singleAudioConsole(3, ordinary) {
		t.Fatal("active console with services and listener rejected")
	}
	for _, bad := range []uint32{0, 2, ^uint32(0)} {
		if singleAudioConsole(bad, ordinary) {
			t.Fatalf("accepted invalid console %d", bad)
		}
	}
	for _, state := range []uint32{windows.WTSActive, windows.WTSConnected, windows.WTSDisconnected, windows.WTSShadow, windows.WTSInit, 99} {
		other := windows.WTS_SESSION_INFO{SessionID: 4, State: state}
		if singleAudioConsole(3, []windows.WTS_SESSION_INFO{active, other}) {
			t.Fatalf("accepted additional session in state %d", state)
		}
		if singleAudioConsole(3, []windows.WTS_SESSION_INFO{{SessionID: 3, State: state}, active}) {
			t.Fatalf("accepted duplicate or ambiguous session in state %d", state)
		}
	}
}

func TestHostAudioWorkerInstance(t *testing.T) {
	type entry = windows.SYSTEM_PROCESS_INFORMATION
	const size = uint32(unsafe.Sizeof(entry{}))
	entries := []entry{
		{SessionID: 0, NextEntryOffset: size},
		{SessionID: 3, UniqueProcessID: 10, CreateTime: 21, NextEntryOffset: size},
		{SessionID: 3, UniqueProcessID: 11},
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&entries[0])), int(size)*len(entries))
	if created := audioProcessSession(buf, 3, 10); created != 21 {
		t.Fatalf("worker start = %d", created)
	}
	entries[1].CreateTime++
	if audioProcessSession(buf, 3, 10) != 22 || audioProcessSession(buf, 3, 12) != 0 {
		t.Fatal("ignored PID reuse or absent worker")
	}
	entries[1].SessionID = 0
	if audioProcessSession(buf, 3, 10) != 0 {
		t.Fatal("Session 0 worker attested a different desktop")
	}
	entries[1].SessionID = 3
	entries[2].SessionID = 4
	if audioProcessSession(buf, 3, 10) != 0 {
		t.Fatal("unlisted session after the worker was ignored")
	}
	entries[2].SessionID = 3
	entries[1].NextEntryOffset = ^uint32(0)
	if audioProcessSession(buf, 3, 10) != 0 || audioProcessSession(buf[:size+1], 3, 10) != 0 {
		t.Fatal("malformed process list was accepted")
	}
}

func TestHostAudioConsoleEvents(t *testing.T) {
	const key = ^uintptr(0)
	calls := 0
	revoke := func() { calls++ }
	hostAudioWindows.Store(key, revoke)
	hostAudioHooks.Store(key, revoke)
	defer hostAudioWindows.Delete(key)
	defer hostAudioHooks.Delete(key)
	// Session change in some *other* session must invalidate topology too.
	for reason := uintptr(1); reason <= 8; reason++ {
		hostAudioWindowEvent(key, hostAudioWTSChange, reason, 1234)
		if calls != int(reason) {
			t.Fatalf("WTS reason %d did not revoke synchronously", reason)
		}
	}
	hostAudioDesktopEvent(key, hostAudioDesktopSwitch, 0, 0, 0, 0, 0)
	hostAudioWindowEvent(key, hostAudioPower, 4, 0) // PBT_APMSUSPEND
	if calls != 10 {
		t.Fatal("desktop switch or suspend failed to revoke")
	}
}

func TestHostAudioObserverCleanup(t *testing.T) {
	// Exercise only our own hidden window. Headless test workers may be
	// denied WTS_ALL or the desktop hook, which must fail registration.
	ready := make(chan uintptr)
	stopping, done, revoked := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(ready)
		pumpHostAudioEvents(ready, stopping, sync.OnceFunc(func() { close(revoked) }))
	}()
	hwnd := <-ready
	if hwnd == 0 {
		<-done
		t.Skip("WTS notifications or desktop hook unavailable on this worker")
	}
	defer func() {
		close(stopping)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("observer did not terminate")
		}
		if _, ok := hostAudioWindows.Load(hwnd); ok {
			t.Fatal("observer registration leaked")
		}
	}()
	if ok, _, err := postMessage.Call(hwnd, hostAudioWTSChange, 7, 1); ok == 0 {
		t.Fatal(err)
	}
	select {
	case <-revoked:
	case <-time.After(3 * time.Second):
		t.Fatal("observer failed to revoke")
	}
}
