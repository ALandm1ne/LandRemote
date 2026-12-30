//go:build windows && amd64

package winclipboard

import (
	"bytes"
	"io"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The consumer knows only the synthetic descriptor and runs in a different
// process. Every call below uses the returned COM vtable, never our callbacks.
type consumerDataObject struct{ table *[12]uintptr }

func consumePublishedFiles(t *testing.T, name string, direct bool) {
	revoke := privateEvent(t, name+"Revoking", false)
	revoked := privateEvent(t, name+"Revoked", false)
	var obj *consumerDataObject
	if direct {
		obj = unmarshalFromParent(t)
	} else if hr, _, _ := ole32.NewProc("OleGetClipboard").Call(uintptr(unsafe.Pointer(&obj))); int32(hr) < 0 || obj == nil {
		t.Fatalf("private OleGetClipboard %#x", hr)
	}
	defer callOLE(obj.table[2], uintptr(unsafe.Pointer(obj)))
	release := ole32.NewProc("ReleaseStgMedium")
	get := func(format string, index int32, kind uint32) *oleMedium {
		t.Helper()
		s, _ := windows.UTF16PtrFromString(format)
		id, _, _ := registerFormat.Call(uintptr(unsafe.Pointer(s)))
		q := oleFormat{id: uint16(id), aspect: aspectContent, index: index, medium: kind}
		var out oleMedium
		hr, _, _ := callOLE(obj.table[3], uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(&q)), uintptr(unsafe.Pointer(&out)))
		if int32(hr) < 0 || out.kind != kind || out.value == 0 {
			t.Fatalf("GetData(%s) %#x, medium %+v", format, hr, out)
		}
		return &out
	}
	offer := fileTestOffer()
	desc := get("FileGroupDescriptorW", -1, tymedGlobal)
	got, err := globalBytes(desc.value, 4096)
	release.Call(uintptr(unsafe.Pointer(desc)))
	want, _ := MarshalFileGroupDescriptorW(offer.Entries)
	if err != nil || !bytes.HasPrefix(got, want) {
		t.Fatal("wrong descriptor", err)
	}

	// Clone inherits the large cursor position, but has a separate range
	// cache and a lifetime independent of the root STGMEDIUM.
	clone := func() *marshalPacket {
		m := get("FileContents", 1, tymedStream)
		defer release.Call(uintptr(unsafe.Pointer(m)))
		stream := (*struct {
			kind    uint32
			stream  *marshalPacket
			release uintptr
		})(unsafe.Pointer(m)).stream
		var pos uint64
		offset := -int64(len(readTail))
		hr, _, _ := callOLE(stream.table[5], m.value, uintptr(offset), io.SeekEnd, uintptr(unsafe.Pointer(&pos)))
		if hr != 0 || pos != uint64(offer.Entries[1].Size+offset) {
			t.Fatalf("Seek %#x, cursor %d", hr, pos)
		}
		var cloned *marshalPacket
		hr, _, _ = callOLE(stream.table[13], m.value, uintptr(unsafe.Pointer(&cloned)))
		if hr != 0 || cloned == nil {
			t.Fatalf("Clone %#x", hr)
		}
		readHalf(t, stream)
		return cloned
	}()
	defer clone.release()
	readHalf(t, clone)

	if err := windows.SetEvent(revoke); err != nil {
		t.Fatal(err)
	}
	if status, err := windows.WaitForSingleObject(revoked, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatal("publisher failed to revoke", status, err)
	}
	var buf [4]byte
	var n uint32
	hr, _, _ := callOLE(clone.table[3], uintptr(unsafe.Pointer(clone)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
	if uint32(hr) != uint32(windows.STG_E_REVERTED) || n != 0 {
		t.Fatalf("cached clone after revocation %#x, n=%d", hr, n)
	}
	t.Log("clone revocation verified")
}

func unmarshalFromParent(t *testing.T) *consumerDataObject {
	t.Helper()
	// Only accept a short packet on the inherited pipe from this test's
	// parent executable. Never unmarshal a file or an environment value.
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(os.Stdin.Fd()), &pid); err != nil || int(pid) != os.Getppid() {
		t.Fatal("missing test parent pipe", err)
	}
	parent, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(parent)
	var path [32768]uint16
	n := uint32(len(path))
	if err := windows.QueryFullProcessImageName(parent, 0, &path[0], &n); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil || self != windows.UTF16ToString(path[:n]) {
		t.Fatal("unexpected test parent", err)
	}
	packet, err := io.ReadAll(io.LimitReader(os.Stdin, testMarshalLimit+1))
	if err != nil || len(packet) == 0 || len(packet) > testMarshalLimit {
		t.Fatal("invalid marshal packet", err)
	}
	stream := memoryStream(t)
	defer stream.release()
	p := uintptr(unsafe.Pointer(stream))
	var written uint32
	hr, _, _ := callOLE(stream.table[4], p, uintptr(unsafe.Pointer(&packet[0])), uintptr(len(packet)), uintptr(unsafe.Pointer(&written)))
	if int32(hr) < 0 || int(written) != len(packet) {
		t.Fatalf("marshal buffer write %#x", hr)
	}
	if hr, _, _ = callOLE(stream.table[5], p, 0, 0, 0); int32(hr) < 0 {
		t.Fatalf("marshal buffer seek %#x", hr)
	}
	var obj *consumerDataObject
	hr, _, _ = ole32.NewProc("CoUnmarshalInterface").Call(p, uintptr(unsafe.Pointer(&iidDataObject)), uintptr(unsafe.Pointer(&obj)))
	if int32(hr) < 0 || obj == nil {
		t.Fatalf("CoUnmarshalInterface %#x", hr)
	}
	return obj
}

func readHalf(t *testing.T, stream *marshalPacket) {
	t.Helper()
	var buf [4]byte
	var n uint32
	hr, _, _ := callOLE(stream.table[3], uintptr(unsafe.Pointer(stream)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
	if hr != 0 || n != uint32(len(buf)) || string(buf[:]) != readTail[:len(buf)] {
		t.Fatalf("Read %#x n=%d %q", hr, n, buf)
	}
}
