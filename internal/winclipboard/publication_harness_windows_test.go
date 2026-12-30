//go:build windows && amd64

package winclipboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/clipboardwire"
)

const (
	oleRole       = "LANDREMOTE_TEST_OLE_PROCESS"
	stationPrefix = "LandRemoteOLETest"
	readTail      = "abcdefgh"
)

func clipboardChild(ctx context.Context, role string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOLEConsumerProcess$", "-test.v")
	cmd.Env = append(os.Environ(), oleRole+"="+role)
	return cmd
}

// The runner never changes its desktop. The COM-only transport exercises
// the same out-of-process proxy even under jobs that forbid creating USER
// objects. The clipboard transport additionally requires a verified private
// window station and desktop in both disposable subprocesses.
func TestOLEConsumerProcess(t *testing.T) {
	role := os.Getenv(oleRole)
	if role == "" {
		for _, mode := range []string{"COM", "Clipboard"} {
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
				defer cancel()
				out, err := clipboardChild(ctx, mode+"Publisher").CombinedOutput()
				if err == nil && mode == "Clipboard" && bytes.Contains(out, []byte("--- SKIP:")) {
					t.Skip(string(out))
				}
				if err != nil || !bytes.Contains(out, []byte("private OLE publication consumed")) {
					t.Fatalf("publisher %v\n%s", err, out)
				}
				t.Logf("%s", out)
			})
		}
		return
	}
	runtime.LockOSThread()
	direct := strings.HasPrefix(role, "COM")
	create := role == "COMPublisher" || role == "ClipboardPublisher"
	name := strings.TrimPrefix(role, "COM")
	if create {
		var nonce [16]byte
		rand.Read(nonce[:])
		name = stationPrefix + hex.EncodeToString(nonce[:])
	}
	if direct {
		if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(windows.CoUninitialize)
	} else {
		attachPrivateOLE(t, name, create)
	}
	if create {
		publishForConsumer(t, name, direct)
	} else {
		consumePublishedFiles(t, name, direct)
	}
}

func attachPrivateOLE(t *testing.T, name string, create bool) {
	t.Helper()
	// Let the child exit with this thread locked, never returning its
	// desktop or message queue to the runtime's worker pool.
	raw, err := hex.DecodeString(strings.TrimPrefix(name, stationPrefix))
	if !strings.HasPrefix(name, stationPrefix) || err != nil || len(raw) != 16 {
		t.Fatal("invalid private station name")
	}
	stationName, _ := windows.UTF16PtrFromString(name)
	deskName, _ := windows.UTF16PtrFromString(name + "Desk")
	var station, desk uintptr
	if create {
		station, _, err = user.NewProc("CreateWindowStationW").Call(uintptr(unsafe.Pointer(stationName)), 0, 0x2f, 0)
	} else {
		station, _, err = user.NewProc("OpenWindowStationW").Call(uintptr(unsafe.Pointer(stationName)), 0, 0x2f)
	}
	if station == 0 {
		if create && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Skip("CreateWindowStationW denied, cannot safely exercise OleSetClipboard")
		}
		t.Fatal("private window station", err)
	}
	if ok, _, e := user.NewProc("SetProcessWindowStation").Call(station); ok == 0 {
		t.Fatal("SetProcessWindowStation", e)
	}
	if create {
		desk, _, err = user.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(deskName)), 0, 0, 0, 0x83, 0)
	} else {
		desk, _, err = user.NewProc("OpenDesktopW").Call(uintptr(unsafe.Pointer(deskName)), 0, 0, 0x83)
	}
	if desk == 0 {
		t.Fatal("private desktop", err)
	}
	if ok, _, e := user.NewProc("SetThreadDesktop").Call(desk); ok == 0 {
		t.Fatal("SetThreadDesktop", e)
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
	current, _, _ := user.NewProc("GetProcessWindowStation").Call()
	threadDesk, _, _ := user.NewProc("GetThreadDesktop").Call(uintptr(windows.GetCurrentThreadId()))
	var flags [3]uint32
	var n uint32
	ok, _, _ := info.Call(current, 1, uintptr(unsafe.Pointer(&flags[0])), unsafe.Sizeof(flags), uintptr(unsafe.Pointer(&n)))
	if ok == 0 || n != 12 || flags[2]&1 != 0 || objectName(current) != name || objectName(threadDesk) != name+"Desk" {
		t.Fatal("refusing OLE outside verified invisible station and desktop")
	}
	if hr, _, _ := ole32.NewProc("OleInitialize").Call(0); int32(hr) < 0 {
		t.Fatalf("OleInitialize %#x", hr)
	}
	t.Cleanup(func() { ole32.NewProc("OleUninitialize").Call() })
}

func privateEvent(t *testing.T, name string, create bool) windows.Handle {
	t.Helper()
	key, _ := windows.UTF16PtrFromString("Local\\" + name)
	var h windows.Handle
	var err error
	if create {
		h, err = windows.CreateEvent(nil, 0, 0, key)
	} else {
		h, err = windows.OpenEvent(windows.EVENT_MODIFY_STATE|windows.SYNCHRONIZE, false, key)
	}
	if err != nil {
		t.Fatal("private test event", err)
	}
	t.Cleanup(func() { windows.CloseHandle(h) })
	return h
}

func publishForConsumer(t *testing.T, name string, direct bool) {
	host, viewer := fileTestManager(t), fileTestManager(t)
	offer := fileTestOffer()
	var pulls, opens, releases, reads atomic.Int32
	var wrongApartment atomic.Bool
	frames, err := host.OfferLocal(t.Context(), offer, time.Minute, func(_ context.Context, r clipboardwire.FileContentPullReq, b []byte) (int, error) {
		pulls.Add(1)
		if r.FileIndex != 1 || r.Offset != offer.Entries[1].Size-int64(len(readTail)) || len(b) != len(readTail) {
			return 0, ErrUnsupported
		}
		return copy(b, readTail), nil
	})
	if err != nil || len(frames) != 1 {
		t.Fatal("source offer", err)
	}
	var assembler clipboardwire.FileOfferAssembler
	remote, err := assembler.Push(frames[0])
	if err != nil || remote == nil {
		t.Fatal("remote metadata", err)
	}
	id := remote.OfferID
	if err := viewer.StageRemote(t.Context(), *remote, time.Minute, fileLoopback(host), nil); err != nil {
		t.Fatal(err)
	}
	apartment := ole32.NewProc("CoGetApartmentType")
	v, err := NewVirtualObject(viewer, id, VirtualHooks{
		MTA:       true,
		Authorize: func(VirtualAccess) bool { return true },
		Open:      func(uint32) { opens.Add(1) },
		Release:   func(uint32) { releases.Add(1) },
		Read: func(_ uint32, _ uint64, _ uint32) {
			var kind, qualifier uint32
			hr, _, _ := apartment.Call(uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(&qualifier)))
			if int32(hr) < 0 || kind != 1 {
				wrongApartment.Store(true)
			} // APTTYPE_MTA
			reads.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	var packet []byte
	if direct {
		packet = marshalForChild(t, v)
	} else {
		if hr, _, _ := oleSetClipboard.Call(v.Pointer()); int32(hr) < 0 {
			t.Fatalf("private OleSetClipboard %#x", hr)
		}
		if hr, _, _ := oleIsCurrentClipboard.Call(v.Pointer()); hr != 0 {
			t.Fatalf("private OleIsCurrentClipboard %#x", hr)
		}
	}
	if err := viewer.CommitRemote(id); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	revoke := privateEvent(t, name+"Revoking", true)
	revoked := privateEvent(t, name+"Revoked", true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	role := name
	if direct {
		role = "COM" + name
	}
	cmd := clipboardChild(ctx, role)
	cmd.Stdin = bytes.NewReader(packet)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// Pump the owner STA while the independent executable queries its real
	// IDataObject proxy. A signal from the consumer retires the grant while
	// it still holds a clone with a populated range cache.
	wait := user.NewProc("MsgWaitForMultipleObjectsEx")
	var msg message
	for {
		select {
		case err := <-done:
			if err != nil || !bytes.Contains(output.Bytes(), []byte("clone revocation verified")) {
				t.Fatalf("OLE consumer %v\n%s", err, output.String())
			}
			if wrongApartment.Load() || pulls.Load() != 2 || reads.Load() != 2 || opens.Load() != 2 || releases.Load() != 2 {
				t.Fatalf("wrong apartment=%v pulls=%d reads=%d opens=%d releases=%d", wrongApartment.Load(), pulls.Load(), reads.Load(), opens.Load(), releases.Load())
			}
			t.Log("private OLE publication consumed via separate process, MTA streams released")
			return
		default:
		}
		if status, err := windows.WaitForSingleObject(revoke, 0); err != nil {
			t.Fatal(err)
		} else if status == windows.WAIT_OBJECT_0 {
			viewer.RevokeRemote(id)
			v.Close()
			if err := windows.SetEvent(revoked); err != nil {
				t.Fatal(err)
			}
		}
		wait.Call(0, 0, 15, 0x04ff, 4) // QS_ALLINPUT | MWMO_INPUTAVAILABLE
		for {
			ok, _, _ := peekMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1)
			if ok == 0 {
				break
			}
			dispatch.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}
}

const testMarshalLimit = 16 << 10

func memoryStream(t *testing.T) *marshalPacket {
	t.Helper()
	var stream *marshalPacket
	if hr, _, _ := ole32.NewProc("CreateStreamOnHGlobal").Call(0, 1, uintptr(unsafe.Pointer(&stream))); int32(hr) < 0 || stream == nil {
		t.Fatalf("CreateStreamOnHGlobal %#x", hr)
	}
	return stream
}

func marshalForChild(t *testing.T, v *VirtualObject) []byte {
	t.Helper()
	stream := memoryStream(t)
	p := uintptr(unsafe.Pointer(stream))
	// MSHCTX_LOCAL, MSHLFLAGS_TABLESTRONG. The publisher always owns
	// CoReleaseMarshalData, including if the child exits without claiming.
	hr, _, _ := ole32.NewProc("CoMarshalInterface").Call(p, uintptr(unsafe.Pointer(&iidDataObject)), v.Pointer(), 0, 0, 1)
	if int32(hr) < 0 {
		stream.release()
		t.Fatalf("CoMarshalInterface %#x", hr)
	}
	t.Cleanup(func() {
		if hr := stream.abandon(); int32(hr) < 0 {
			t.Errorf("CoReleaseMarshalData %#x", hr)
		}
	})
	var n uint64
	hr, _, _ = callOLE(stream.table[5], p, 0, 1, uintptr(unsafe.Pointer(&n)))
	if int32(hr) < 0 || n == 0 || n > testMarshalLimit {
		t.Fatalf("marshal length %d, %#x", n, hr)
	}
	var h uintptr
	hr, _, _ = ole32.NewProc("GetHGlobalFromStream").Call(p, uintptr(unsafe.Pointer(&h)))
	if int32(hr) < 0 {
		t.Fatalf("GetHGlobalFromStream %#x", hr)
	}
	data, err := globalBytes(h, testMarshalLimit)
	if err != nil || uint64(len(data)) < n {
		t.Fatal("invalid marshal buffer", err)
	}
	return data[:n]
}
