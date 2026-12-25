package transfer

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Junctions use a different reparse tag from symlinks and can be created
// without the Windows symbolic-link privilege. No shell or elevated setup.
func testJunction(target, link string) error {
	if err := os.Mkdir(link, 0700); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	substitute, _ := windows.UTF16FromString("\\??\\" + target)
	display, _ := windows.UTF16FromString(target)
	buf := make([]byte, 16)
	for _, unit := range append(substitute, display...) {
		buf = binary.LittleEndian.AppendUint16(buf, unit)
	}
	binary.LittleEndian.PutUint32(buf, windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buf[4:], uint16(len(buf)-8))
	binary.LittleEndian.PutUint16(buf[10:], uint16(len(substitute)*2-2))
	binary.LittleEndian.PutUint16(buf[12:], uint16(len(substitute)*2))
	binary.LittleEndian.PutUint16(buf[14:], uint16(len(display)*2-2))
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
}

func TestDirJunctionEscape(t *testing.T) {
	testDirLinkEscape(t, testJunction)
}

func TestResumeJunctionEscape(t *testing.T) {
	for _, mode := range []string{"ancestor", "partial", "sidecar"} {
		t.Run(mode, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			q, data := resumeFixture()
			link := filepath.Join(dir, "link")
			if mode == "ancestor" {
				q.RelativePath = "link/result.txt"
			} else {
				link = dropResumeAt(t, dir, q, data, 1)
				if mode == "sidecar" {
					link += ".json"
				}
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			if err := testJunction(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := newResumePipe(t, dir).send(t, q, data); err == nil {
				t.Fatal("accepted reparse point")
			}
			checkResumeEntries(t, outside, 0)
		})
	}
}

func TestMultiDriveJunction(t *testing.T) { checkDriveLink(t, testJunction) }

func TestSubdirCheckpointStoreShortPath(t *testing.T) {
	root := t.TempDir()
	longSub := filepath.Join(root, "VeryLongFolderNameFor83Alias")
	if err := os.MkdirAll(longSub, 0700); err != nil {
		t.Fatal(err)
	}
	in, err := windows.UTF16PtrFromString(longSub)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 260)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		t.Skipf("short path unavailable: %v", err)
	}
	shortSub := windows.UTF16ToString(buf[:n])
	vol := filepath.VolumeName(shortSub)
	if vol == "" || len(shortSub) <= len(vol)+1 {
		t.Skipf("unexpected short path %q", shortSub)
	}
	store, err := NewSubdirCheckpointStore(vol+"\\", filepath.ToSlash(shortSub[len(vol)+1:]))
	if err != nil {
		t.Fatalf("NewSubdirCheckpointStore(%q): %v", shortSub, err)
	}
	defer store.Close()
	if err := store.Discard(ResumeQuery{TransferID: 1, FileID: 1, RelativePath: "sample.bin"}); err != nil {
		t.Fatalf("Discard via short-path store failed: %v", err)
	}
}
