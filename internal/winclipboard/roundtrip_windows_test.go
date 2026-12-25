//go:build windows

package winclipboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"image"
	"image/png"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/clipboardwire"
)

// Only the disposable subprocess changes its process window station. Neither
// an environment variable nor a test flag can bypass the isolation checks.
func TestIsolatedClipboardRoundtrip(t *testing.T) {
	const child = "LANDREMOTE_TEST_PRIVATE_WINSTA"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIsolatedClipboardRoundtrip$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("private clipboard subprocess: %v\n%s", err, out)
		}
		if bytes.Contains(out, []byte("--- SKIP:")) {
			t.Skip(string(out))
		}
		if !bytes.Contains(out, []byte("--- PASS: TestIsolatedClipboardRoundtrip")) {
			t.Fatalf("missing isolated result: %s", out)
		}
		return
	}
	runtime.LockOSThread()
	// Station and desktop handles live until the subprocess exits. Never
	// restore an interactive station while a test window exists.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := "LandRemoteTest" + hex.EncodeToString(nonce[:])
	stationName, _ := windows.UTF16PtrFromString(name)
	desktopName, _ := windows.UTF16PtrFromString(name + "Desk")
	// Enumerate desktops, read attributes, clipboard, create desktop, atoms.
	station, _, err := user.NewProc("CreateWindowStationW").Call(uintptr(unsafe.Pointer(stationName)), 0, 0x2f, 0)
	if station == 0 {
		t.Skip("private station unavailable", err)
	}
	if ok, _, e := user.NewProc("SetProcessWindowStation").Call(station); ok == 0 {
		t.Skip("cannot attach private station", e)
	}
	desk, _, e := user.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(desktopName)), 0, 0, 0, 0x83, 0)
	if desk == 0 {
		t.Skip("private desktop unavailable", e)
	}
	if ok, _, e := user.NewProc("SetThreadDesktop").Call(desk); ok == 0 {
		t.Skip("cannot attach private desktop", e)
	}
	info := user.NewProc("GetUserObjectInformationW")
	objectName := func(h uintptr) string {
		var b [256]uint16
		var n uint32
		if ok, _, _ := info.Call(h, 2, uintptr(unsafe.Pointer(&b[0])), unsafe.Sizeof(b), uintptr(unsafe.Pointer(&n))); ok == 0 {
			return ""
		}
		return windows.UTF16ToString(b[:])
	}
	isolated := func() bool {
		current, _, _ := user.NewProc("GetProcessWindowStation").Call()
		threadDesk, _, _ := user.NewProc("GetThreadDesktop").Call(uintptr(windows.GetCurrentThreadId()))
		var flags [3]uint32
		var n uint32
		ok, _, _ := info.Call(current, 1, uintptr(unsafe.Pointer(&flags[0])), unsafe.Sizeof(flags), uintptr(unsafe.Pointer(&n)))
		return ok != 0 && n == 12 && flags[2]&1 == 0 && objectName(current) == name && objectName(threadDesk) == name+"Desk"
	}
	if !isolated() {
		t.Skip("cannot verify invisible private station and thread desktop")
	}
	// All Win32 calls, including synchronous owner messages, stay on this
	// verified thread. Only the synthetic network callback runs elsewhere.
	classOnce.Do(initClass)
	if classErr != nil {
		t.Fatal(classErr)
	}
	h, _, e := create.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, ^uintptr(2), 0, uintptr(instance), 0)
	if h == 0 {
		t.Fatal(e)
	}
	pngName, _ := windows.UTF16PtrFromString("PNG")
	id, _, e := registerFormat.Call(uintptr(unsafe.Pointer(pngName)))
	if id == 0 {
		t.Fatal(e)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewNRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	var calls int
	w := &Watcher{opts: Options{Origin: "local", Allowed: isolated, Render: func(_ context.Context, r clipboardwire.Message, _ uint32) (Rendered, error) {
		calls++
		if r.Format == clipboardwire.FormatPNG {
			return rendered(img.Bytes()), nil
		}
		return rendered([]byte("abc")), nil
	}}}
	n := native{h, id, w}
	w.ops = n
	windowsByHandle.Store(h, listenerWindow{n, make(chan struct{}, 1)})
	defer windowsByHandle.Delete(h)
	defer destroy.Call(h)
	w.ResetBaseline()
	if w.transitionErr != nil {
		t.Fatal(w.transitionErr)
	}
	if n.sequence() == 0 {
		if err := n.opened(isolated, func() error {
			if ok, _, e := emptyClip.Call(); ok == 0 {
				return e
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if n.sequence() == 0 {
			t.Skip("private station sequence unavailable")
		}
	}
	m := remoteOffer()
	m.Format |= clipboardwire.FormatPNG
	m.PNGLen = uint32(img.Len())
	if err := w.InstallRemoteOffer(m); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("eager materialization")
	}
	if err := n.opened(isolated, func() error {
		for _, format := range []uintptr{cfText, id, cfDIB} {
			handle, _, err := getData.Call(format)
			if handle == 0 {
				t.Errorf("GetClipboardData(%d): %v", format, err)
				return ErrNoUpdate
			}
			b, err := globalBytes(handle, 1<<20)
			if err != nil {
				return err
			}
			switch format {
			case cfText:
				if !bytes.HasPrefix(b, []byte{'a', 0, 'b', 0, 'c', 0, 0, 0}) {
					t.Error("invalid UTF-16")
				}
			case id:
				if !bytes.HasPrefix(b, img.Bytes()) {
					t.Error("invalid PNG")
				}
			case cfDIB:
				if _, err := DIBToPNG(b); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("unexpected requests", calls)
	}
	if err := w.SetSuspended(true); err != nil {
		t.Fatal(err)
	}
	isolatedOLEFiles(t, isolated)
}

// A private thread queue exercises the real WM_QUIT fallback without
// registering a listener or accessing the desktop clipboard.
func TestListenerCloseFallback(t *testing.T) {
	ready := make(chan uintptr, 1)
	done, stopped := make(chan struct{}), make(chan struct{})
	result := make(chan uint32, 1)
	go func() {
		runtime.LockOSThread()
		defer close(done)
		var m message
		peekMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 0)
		ready <- uintptr(windows.GetCurrentThreadId())
		for {
			v, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(v) <= 0 {
				result <- m.msg
				return
			}
		}
	}()
	thread := <-ready
	go func() { <-done; close(stopped) }()
	attempts := 0
	w := &Watcher{stop: func() error {
		return stopListener(done, stopped, func() bool { attempts++; return false }, thread)
	}}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if msg := <-result; msg != 0x12 || attempts != 1 {
		t.Fatal("missing WM_QUIT", msg, attempts)
	}
	if err := w.Close(); err != nil || attempts != 1 {
		t.Fatal("repeated shutdown", err)
	}
}
