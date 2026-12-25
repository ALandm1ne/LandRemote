//go:build windows

package wintransfer

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"landremote/internal/transfer"
)

func TestStoreCommitAbort(t *testing.T) {
	dir := t.TempDir()
	ctx, e := NewUserContext()
	if e != nil {
		t.Fatal(e)
	}
	defer ctx.Close()
	s := Store{ctx}
	o := transfer.Offer{TransferID: 1, TargetKind: transfer.Explicit, DestDir: dir}
	if d, e := s.Resolve(o); e != nil || d != dir {
		t.Fatalf("resolve %q: %v", d, e)
	}
	data := []byte("content")
	f := transfer.OfferFile{FileID: 1, Name: "file.txt", Size: int64(len(data))}
	for _, want := range []string{"file.txt", "file (1).txt"} {
		v, e := s.Create(dir, f)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = v.Write(data); e != nil {
			t.Fatal(e)
		}
		name, e := v.Commit(f.Size, sha256.Sum256(data))
		if e != nil || name != want {
			t.Fatalf("commit %q: %v", name, e)
		}
		b, e := os.ReadFile(filepath.Join(dir, name))
		if e != nil || string(b) != string(data) {
			t.Fatal(e, string(b))
		}
	}
	for _, abort := range []bool{false, true} {
		v, e := s.Create(dir, f)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = v.Write(data); e != nil {
			t.Fatal(e)
		}
		if abort {
			if e := v.Abort(); e != nil {
				t.Fatal(e)
			}
		} else if _, e := v.Commit(f.Size, [32]byte{}); e == nil {
			t.Fatal("accepted hash mismatch")
		}
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 2 {
		t.Fatal(entries, e)
	}
}

func TestPathValidation(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "plain")
	if e := os.WriteFile(p, nil, 0600); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"relative", "C:downloads", `\\server\share`, `\\?\C:\Windows`, `\\.\C:\Windows`, p, filepath.Join(d, "missing"), d + `\..\elsewhere`} {
		if CheckNoReparsePointEscape(p) == nil {
			t.Errorf("accepted %q", p)
		}
	}
}

func TestJunction(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(base, "redirect")
	if e := makeJunction(link, outside); e != nil {
		t.Fatal(e)
	}
	if e := CheckNoReparsePointEscape(link); e == nil {
		t.Fatal("accepted directory junction")
	}
	if e := os.Mkdir(filepath.Join(outside, "sub"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := CheckNoReparsePointEscape(filepath.Join(link, "sub")); e == nil {
		t.Fatal("followed an intermediate junction")
	}
}

func TestPinnedDestination(t *testing.T) {
	d := filepath.Join(t.TempDir(), "destination")
	if err := os.Mkdir(d, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, e := NewUserContext()
	if e != nil {
		t.Fatal(e)
	}
	defer ctx.Close()
	s := Store{ctx}
	f, e := s.Create(d, transfer.OfferFile{Name: "x"})
	if e != nil {
		t.Fatal(e)
	}
	defer f.Abort()
	if e := os.Rename(d, d+"-moved"); e == nil {
		os.Rename(d+"-moved", d)
		t.Fatal("destination was movable while receiving")
	}
}

func makeJunction(link, target string) error {
	// Set a mount-point reparse buffer directly to avoid invoking a shell.
	if e := os.Mkdir(link, 0700); e != nil {
		return e
	}
	p, e := windows.UTF16PtrFromString(link)
	if e != nil {
		return e
	}
	h, e := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(h)
	substitute, _ := windows.UTF16FromString("\\??\\" + target)
	printName, _ := windows.UTF16FromString(target)
	b := make([]byte, 16)
	for _, s := range [][]uint16{substitute, printName} {
		for _, c := range s {
			b = append(b, byte(c), byte(c>>8))
		}
	}
	binary.LittleEndian.PutUint32(b, windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(b[4:], uint16(len(b)-8))
	binary.LittleEndian.PutUint16(b[10:], uint16(2*len(substitute)-2))
	binary.LittleEndian.PutUint16(b[12:], uint16(2*len(substitute)))
	binary.LittleEndian.PutUint16(b[14:], uint16(2*len(printName)-2))
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil)
}
