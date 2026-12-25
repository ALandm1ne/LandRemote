package transfer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMultiDrivePaths(t *testing.T) {
	for in, want := range map[string]string{
		"computer": "computer", "c:": "C:", "c:\\": "C:", "d:\\a/./b": "D:/a/b", "Downloads/file.txt": "Downloads/file.txt", "": "",
	} {
		p, err := ParseManagerPath(in, true)
		if err != nil || p.String() != want {
			t.Errorf("%q: %v, %v", in, p, err)
		}
	}
	for _, in := range []string{"C:relative", "C://server/share", "D:/x/../a", "/abs", "\\\\server\\share", "\\\\?\\C:\\x", "\\\\.\\NUL", "1:/x", "C:/a/.LandRemote-part", "C:/a/LPT1.txt", "C:/b:ads", "C:/file. ", "D:/a\x01", "D:/a\x7f", "D:/" + strings.Repeat("x/", 65)} {
		if _, err := ParseManagerPath(in, true); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
	for _, in := range []string{"C:", "C:/", "d:\\."} {
		if _, err := ParseManagerPath(in, false); !errors.Is(err, ErrPathOutsideRoot) {
			t.Errorf("accepted root %q: %v", in, err)
		}
	}
	for _, entry := range []DirEntry{{Name: "C:"}, {Name: "c:", IsDir: true}, {Name: "C:/", IsDir: true}, {Name: "1:", IsDir: true}} {
		b, err := EncodeDirResponse(DirResponse{RequestID: 1, Entries: []DirEntry{entry}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = DecodeDirResponse(b); err == nil {
			t.Errorf("accepted %+v", entry)
		}
	}
}

func TestMultiDriveOperations(t *testing.T) {
	d := DriveRoots{"D:": t.TempDir(), "C:": t.TempDir()}
	call := func(q DirRequest, want DirErrorCode) DirResponse {
		t.Helper()
		q.RequestID = 7
		b, err := EncodeDirResponse(d.Do(q))
		if err != nil {
			t.Fatal(err)
		}
		r, err := DecodeDirResponse(b)
		if err != nil || r.RequestID != 7 || r.Error != want {
			t.Fatalf("%+v: %+v, %v, want %q", q, r, err, want)
		}
		return r
	}
	for i, name := range []string{"C:", "D:"} {
		r := call(DirRequest{Op: DirList, Path: Computer, Limit: 1, Offset: i}, "")
		if len(r.Entries) != 1 || !r.Entries[0].IsDir || r.Entries[0].Name != name || r.NextOffset != 1-i {
			t.Fatal(r)
		}
	}
	call(DirRequest{Op: DirList, Path: Computer, Offset: -1}, ErrLimitExceeded)
	call(DirRequest{Op: DirList, Path: "Z:"}, ErrPathOutsideRoot)
	for _, op := range []DirOperation{DirDelete, DirMkdir, DirRename} {
		call(DirRequest{Op: op, Path: Computer}, ErrPermissionDenied)
		call(DirRequest{Op: op, Path: "C:"}, ErrPathOutsideRoot)
	}
	call(DirRequest{Op: DirMkdir, Path: "c:\\dir"}, "")
	call(DirRequest{Op: DirRename, Path: "C:/dir", Destination: "D:/dir"}, ErrPathOutsideRoot)
	call(DirRequest{Op: DirRename, Path: "C:/dir", Destination: "C:"}, ErrPathOutsideRoot)
	call(DirRequest{Op: DirRename, Path: "C:/dir", Destination: "other"}, ErrPathOutsideRoot)
	if r := call(DirRequest{Op: DirRename, Path: "C:/dir", Destination: "c:/new"}, ""); r.Path != "C:/new" {
		t.Fatal(r)
	}
	call(DirRequest{Op: DirDelete, Path: "C:/new"}, "")
	store, err := NewDriveCheckpointStore(d["C:"], "C:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, name := range []string{"D:/data", "data", "C:/../bad", "C:", "C:/x/.landremote-part"} {
		if err := store.Discard(ResumeQuery{TransferID: 1, FileID: 1, RelativePath: name}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestMultiDriveSymlink(t *testing.T) { checkDriveLink(t, os.Symlink) }

func checkDriveLink(t *testing.T, link func(string, string) error) {
	d := DriveRoots{"C:": t.TempDir(), "D:": t.TempDir()}
	if err := link(d["D:"], filepath.Join(d["C:"], "link")); err != nil {
		t.Skipf("link unavailable: %v", err)
	}
	for _, q := range []DirRequest{{Op: DirList, Path: "C:/link"}, {Op: DirMkdir, Path: "C:/link/new"}} {
		if r := d.Do(q); r.Error != ErrPathOutsideRoot {
			t.Fatal(r)
		}
	}
	store, err := NewDriveCheckpointStore(d["C:"], "C:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Discard(ResumeQuery{TransferID: 1, FileID: 1, RelativePath: "C:/link/file"}); !errors.Is(err, ErrPathOutsideRoot) {
		t.Fatal(err)
	}
}
