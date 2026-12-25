package winclipboard

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

// Exercise the actual Windows callback calling convention and medium ownership
// in memory. Do not read or write the desktop clipboard.
func TestOLEVirtualFiles(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
		t.Fatal(err)
	}
	defer windows.CoUninitialize()
	m := fileTestManager(t)
	offer := fileTestOffer()
	var calls atomic.Int32
	pull := filePullFunc(func(_ context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
		calls.Add(1)
		if r.FileIndex != 1 || r.Offset != offer.Entries[1].Size-3 || r.Length != 3 {
			return nil, ErrUnsupported
		}
		return []byte("abc"), nil
	})
	if err := m.InstallRemote(t.Context(), offer, time.Minute, pull, nil); err != nil {
		t.Fatal(err)
	}
	allowed := true
	f := &oleFiles{manager: m, id: offer.OfferID, allowed: func() bool { return allowed }, descriptor: 0xc010, contents: 0xc011}
	obj := f.object(nil)
	defer obj.release()
	ptr := uintptr(unsafe.Pointer(obj))
	var out *oleObject
	hr, _, _ := syscall.SyscallN(oleDataTable[0], ptr, uintptr(unsafe.Pointer(&iidDataObject)), uintptr(unsafe.Pointer(&out)))
	if hr != 0 || out != obj || out.release() != 1 {
		t.Fatalf("QueryInterface(IDataObject): %#x %p", hr, out)
	}
	if obj.query(&iidStream, &out) != windows.E_NOINTERFACE || out != nil {
		t.Fatal("IDataObject exposed IStream")
	}
	var enum *struct{ table *[4]uintptr }
	hr, _, _ = syscall.SyscallN(oleDataTable[8], ptr, 1, uintptr(unsafe.Pointer(&enum)))
	if hr != 0 || enum == nil {
		t.Fatalf("EnumFormatEtc: %#x", hr)
	}
	defer syscall.SyscallN(enum.table[2], uintptr(unsafe.Pointer(enum)))
	var formats [2]oleFormat
	var n uint32
	hr, _, _ = syscall.SyscallN(enum.table[3], uintptr(unsafe.Pointer(enum)), 2, uintptr(unsafe.Pointer(&formats[0])), uintptr(unsafe.Pointer(&n)))
	if hr != 0 || n != 2 || formats[0].id != f.descriptor || formats[1].id != f.contents {
		t.Fatalf("IEnumFORMATETC::Next: %#x %d %+v", hr, n, formats)
	}
	for i := range formats {
		if hr, _, _ = syscall.SyscallN(oleDataTable[5], ptr, uintptr(unsafe.Pointer(&formats[i]))); hr != 0 {
			t.Fatalf("format probe %d %#x", i, hr)
		}
	}
	release := windows.NewLazySystemDLL("ole32.dll").NewProc("ReleaseStgMedium")
	var desc, medium oleMedium
	hr, _, _ = syscall.SyscallN(oleDataTable[3], ptr, uintptr(unsafe.Pointer(&formats[0])), uintptr(unsafe.Pointer(&desc)))
	if hr != 0 || desc.kind != tymedGlobal || desc.release != 0 || desc.value == 0 {
		t.Fatalf("descriptor: %#x %+v", hr, desc)
	}
	b, err := globalBytes(desc.value, 4096)
	release.Call(uintptr(unsafe.Pointer(&desc)))
	want, _ := m.Descriptor(offer.OfferID)
	if err != nil || !bytes.HasPrefix(b, want) {
		t.Fatal("invalid descriptor bytes", err)
	}
	q := formats[1]
	for _, index := range []int32{-1, 0, 3} {
		q.index = index
		if obj.getData(&q, &medium) != windows.DV_E_LINDEX || medium.value != 0 {
			t.Fatalf("accepted invalid index %d", index)
		}
	}
	q.index = 1
	hr, _, _ = syscall.SyscallN(oleDataTable[3], ptr, uintptr(unsafe.Pointer(&q)), uintptr(unsafe.Pointer(&medium)))
	if hr != 0 || medium.kind != tymedStream || medium.release != 0 || medium.value == 0 {
		t.Fatalf("FileContents: %#x %+v", hr, medium)
	}
	defer release.Call(uintptr(unsafe.Pointer(&medium)))
	runtime.GC()
	stream := medium.value
	var st oleStat
	hr, _, _ = syscall.SyscallN(oleStreamTable[12], stream, uintptr(unsafe.Pointer(&st)), 1)
	if hr != 0 || st.kind != 2 || st.size != uint64(offer.Entries[1].Size) {
		t.Fatalf("Stat: %#x %+v", hr, st)
	}
	var pos uint64
	if unsafe.Sizeof(uintptr(0)) == 8 {
		hr, _, _ = syscall.SyscallN(oleStreamTable[5], stream, ^uintptr(2), io.SeekEnd, uintptr(unsafe.Pointer(&pos)))
	} else {
		hr, _, _ = syscall.SyscallN(oleStreamTable[5], stream, ^uintptr(2), ^uintptr(0), io.SeekEnd, uintptr(unsafe.Pointer(&pos)))
	}
	if hr != 0 || pos != st.size-3 || calls.Load() != 0 {
		t.Fatalf("Seek: %#x pos=%d pulls=%d", hr, pos, calls.Load())
	}
	var clone *oleObject
	hr, _, _ = syscall.SyscallN(oleStreamTable[13], stream, uintptr(unsafe.Pointer(&clone)))
	if hr != 0 || clone == nil || calls.Load() != 0 {
		t.Fatalf("Clone: %#x", hr)
	}
	defer clone.release()
	var buf [4]byte
	hr, _, _ = syscall.SyscallN(oleStreamTable[3], stream, uintptr(unsafe.Pointer(&buf[0])), 4, uintptr(unsafe.Pointer(&n)))
	if hr != 1 || n != 3 || string(buf[:n]) != "abc" || calls.Load() != 1 {
		t.Fatalf("Read: %#x n=%d %q pulls=%d", hr, n, buf, calls.Load())
	}
	allowed = false
	if clone.read(&buf[0], 1, &n) != windows.STG_E_REVERTED || n != 0 || obj.queryData(&q) != windows.E_ACCESSDENIED {
		t.Fatal("disabled offer readable")
	}
	allowed = true
	m.Revoke()
	if obj.queryData(&q) != windows.E_ACCESSDENIED || clone.read(&buf[0], 1, &n) != windows.STG_E_REVERTED || calls.Load() != 1 {
		t.Fatal("stale object or stream survived revocation")
	}
}

func TestOLEStreamCopyTo(t *testing.T) {
	m := fileTestManager(t)
	offer := fileTestOffer()
	offer.Entries[1].Size = 7
	if err := m.InstallRemote(t.Context(), offer, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	f := &oleFiles{manager: m, id: offer.OfferID, allowed: func() bool { return true }}
	stream := f.object(fileTestOpen(t, m, t.Context()))
	defer stream.release()
	var read, written uint64
	dst := &oleDestination{table: &[5]uintptr{4: windows.NewCallback(func(_ uintptr, _ *byte, n uint32, out *uint32) windows.Handle {
		*out = n
		return windows.S_OK
	})}}
	for _, tc := range []struct {
		count, want uint64
		hr          windows.Handle
	}{
		{7, 7, windows.S_OK}, {1, 0, windows.S_FALSE}, {0, 0, windows.S_OK}, {12, 7, windows.S_FALSE},
	} {
		if tc.count == 12 {
			if hr := stream.seek(0, io.SeekStart, nil); hr != windows.S_OK {
				t.Fatal(hr)
			}
		}
		if hr := stream.copyTo(dst, tc.count, &read, &written); hr != tc.hr || read != tc.want || written != tc.want {
			t.Fatalf("CopyTo(%d): %#x read %d written %d", tc.count, hr, read, written)
		}
	}
	if nn := stream.addRef(); nn != 2 || stream.release() != 1 || len(m.streams) != 1 {
		t.Fatal("bad reference count")
	}
}

// Called only by TestIsolatedClipboardRoundtrip in its disposable child,
// after the private station and thread desktop have both been verified.
func isolatedOLEFiles(t *testing.T, isolated func() bool) {
	t.Helper()
	if !isolated() {
		t.Fatal("lost private desktop")
	}
	ole := windows.NewLazySystemDLL("ole32.dll")
	if hr, _, _ := ole.NewProc("OleInitialize").Call(0); int32(hr) < 0 {
		t.Fatalf("OleInitialize: %#x", hr)
	}
	defer ole.NewProc("OleUninitialize").Call()
	m := fileTestManager(t)
	offer := fileTestOffer()
	data := []byte("paste on demand")
	offer.Entries[1].Size = int64(len(data))
	var calls atomic.Int32
	pull := filePullFunc(func(_ context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
		calls.Add(1)
		if r.FileIndex != 1 || r.Offset != 0 || r.Length != uint32(len(data)) {
			return nil, ErrUnsupported
		}
		return bytes.Clone(data), nil
	})
	if err := m.InstallRemote(t.Context(), offer, time.Minute, pull, nil); err != nil {
		t.Fatal(err)
	}
	cleanup, _, err := setOLEFiles(m, offer.OfferID, isolated)
	if err != nil {
		t.Fatal("cannot publish virtual files", err)
	}
	defer cleanup()
	if !isolated() {
		t.Fatal("lost private desktop")
	}
	var obj *struct{ table *[12]uintptr }
	if hr, _, _ := ole.NewProc("OleGetClipboard").Call(uintptr(unsafe.Pointer(&obj))); int32(hr) < 0 || obj == nil {
		t.Fatalf("OleGetClipboard: %#x", hr)
	}
	defer syscall.SyscallN(obj.table[2], uintptr(unsafe.Pointer(obj)))
	release := ole.NewProc("ReleaseStgMedium")
	get := func(name string, index int32, kind uint32) *oleMedium {
		t.Helper()
		s, _ := windows.UTF16PtrFromString(name)
		format, _, _ := registerFormat.Call(uintptr(unsafe.Pointer(s)))
		q := oleFormat{id: uint16(format), aspect: aspectContent, index: index, medium: kind}
		var out oleMedium
		hr, _, _ := syscall.SyscallN(obj.table[3], uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(&q)), uintptr(unsafe.Pointer(&out)))
		if int32(hr) < 0 || out.kind != kind || out.value == 0 {
			t.Fatalf("GetData(%s): %#x %+v", name, hr, out)
		}
		return &out
	}
	descriptor := get("FileGroupDescriptorW", -1, tymedGlobal)
	b, err := globalBytes(descriptor.value, 4096)
	release.Call(uintptr(unsafe.Pointer(descriptor)))
	want, _ := m.Descriptor(offer.OfferID)
	if err != nil || !bytes.HasPrefix(b, want) {
		t.Fatal("bad virtual descriptor", err)
	}
	medium := get("FileContents", 1, tymedStream)
	defer release.Call(uintptr(unsafe.Pointer(medium)))
	if calls.Load() != 0 {
		t.Fatal("file pulled before IStream::Read")
	}
	stream := (*struct {
		kind    uint32
		stream  *struct{ table *[14]uintptr }
		release uintptr
	})(unsafe.Pointer(medium)).stream
	buf := make([]byte, len(data))
	var n uint32
	hr, _, _ := syscall.SyscallN(stream.table[3], medium.value, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
	if hr != 0 || int(n) != len(buf) || !bytes.Equal(buf, data) || calls.Load() != 1 {
		t.Fatalf("private OLE read: %#x %d %q calls=%d", hr, n, buf, calls.Load())
	}
	m.Revoke()
	hr, _, _ = syscall.SyscallN(stream.table[3], medium.value, uintptr(unsafe.Pointer(&buf[0])), 1, uintptr(unsafe.Pointer(&n)))
	if int32(hr) >= 0 || n != 0 || calls.Load() != 1 {
		t.Fatalf("revoked OLE stream still live: %#x %d", hr, n)
	}
}

func TestOLELostOwnershipDuringRead(t *testing.T) {
	m := fileTestManager(t)
	offer := fileTestOffer()
	var owns atomic.Bool
	owns.Store(true)
	started := make(chan struct{})
	canceled := make(chan struct{})
	pull := filePullFunc(func(ctx context.Context, _ clipboardwire.FileContentPullReq) ([]byte, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})
	if err := m.InstallRemote(t.Context(), offer, time.Minute, pull, nil); err != nil {
		t.Fatal(err)
	}
	f := &oleFiles{manager: m, id: offer.OfferID, allowed: owns.Load}
	s := f.object(fileTestOpen(t, m, t.Context()))
	defer s.release()
	read := make(chan windows.Handle, 1)
	go func() {
		var b byte
		read <- s.read(&b, 1, nil)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing pull")
	}
	owns.Store(false)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked pull survived loss of ownership")
	}
	if hr := <-read; hr != windows.STG_E_REVERTED {
		t.Fatalf("read after ownership loss: %#x", hr)
	}
	owns.Store(true)
	if _, err := m.Descriptor(offer.OfferID); err == nil {
		t.Fatal("stale descriptor survived loss of ownership")
	}
}

func TestOLEInstallAbandoned(t *testing.T) {
	w := &Watcher{fileInstalls: make(chan func(), 1)}
	publish := func(func() bool) { t.Error("abandoned install published") }
	var delayed func()
	stopped := make(chan struct{})
	postDelayed := func() bool {
		delayed = <-w.fileInstalls
		close(stopped)
		return true
	}
	if err := w.dispatchFileInstall(postDelayed, stopped, time.Second, publish); err != ErrPaused {
		t.Fatal("unexpected shutdown result", err)
	}
	delayed()
	if err := w.dispatchFileInstall(func() bool { return true }, nil, 0, publish); err != ErrPaused || len(w.fileInstalls) != 0 {
		t.Fatal("lost message blocked queue", err)
	}
	if err := w.dispatchFileInstall(func() bool { return false }, nil, time.Second, publish); err != ErrUnsupported || len(w.fileInstalls) != 0 {
		t.Fatal("failed post blocked queue", err)
	}
	var published bool
	postNow := func() bool { (<-w.fileInstalls)(); return true }
	if err := w.dispatchFileInstall(postNow, nil, time.Second, func(abandoned func() bool) { published = !abandoned() }); err != nil || !published {
		t.Fatal("next install unavailable", err)
	}
}
