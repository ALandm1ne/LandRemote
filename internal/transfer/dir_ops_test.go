package transfer

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func testDirService(t *testing.T) (*DirService, string) {
	t.Helper()
	root := t.TempDir()
	s, err := NewDirService(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s, root
}

func dirCall(t *testing.T, s *DirService, q DirRequest, want DirErrorCode) DirResponse {
	t.Helper()
	q.RequestID = 1<<63 + 7
	b, err := EncodeDirRequest(q)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Inspect(b); err == nil {
		t.Fatal("accepted a v2 directory request as Slice 3")
	}
	out, err := s.Handle(b)
	if err != nil || len(out) > MaxWireMessageBytes {
		t.Fatalf("%+v: response bytes=%d, err=%v", q, len(out), err)
	}
	r, err := DecodeDirResponse(out)
	if err != nil || r.RequestID != q.RequestID || r.Error != want {
		t.Fatalf("%+v: got %+v, %v, want error %q", q, r, err, want)
	}
	if want != "" && string(out[header:]) != `{"error":"`+string(want)+`"}` {
		t.Fatalf("unexpected error payload: %s", out[header:])
	}
	return r
}

func TestDirOperations(t *testing.T) {
	s, root := testDirService(t)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "parent/sub"}, ErrNotFound)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "parent/./sub", Parents: true}, "")
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "parent/sub", Parents: true}, ErrAlreadyExists)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "other"}, "")
	name := filepath.Join(root, "parent", "file.txt")
	if err := os.WriteFile(name, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0400); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	r := dirCall(t, s, DirRequest{Op: DirList, Path: "parent"}, "")
	if len(r.Entries) != 2 || r.Entries[0].Name != "file.txt" || r.Entries[0].IsDir ||
		!r.Entries[0].ReadOnly || r.Entries[0].Size != 3 || !r.Entries[0].ModTime.Equal(info.ModTime()) ||
		r.Entries[1].Name != "sub" || !r.Entries[1].IsDir {
		t.Fatal(r)
	}
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "parent"}, ErrNotEmpty)
	dirCall(t, s, DirRequest{Op: DirRename, Path: "parent", Destination: "other", ConflictPolicy: ConflictOverwrite}, ErrAlreadyExists)
	dirCall(t, s, DirRequest{Op: DirRename, Path: "parent", Destination: "other/moved"}, "")
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "other"}, ErrNotEmpty)
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "other/moved/sub"}, "")
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "other", Recursive: true}, "")
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "other", Recursive: true}, ErrNotFound)
	if r := dirCall(t, s, DirRequest{Op: DirList}, ""); len(r.Entries) != 0 {
		t.Fatal(r)
	}
}

func TestDirRenameConflicts(t *testing.T) {
	s, root := testDirService(t)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "folder"}, "")
	for name, data := range map[string]string{"source": "new", "folder/a.tar.gz": "old"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(data) != want {
			t.Fatal(name, string(data), err)
		}
	}
	q := DirRequest{Op: DirRename, Path: "source", Destination: "folder/a.tar.gz", ConflictPolicy: ConflictSkip}
	if r := dirCall(t, s, q, ""); !r.Skipped || r.Renamed || r.Path != q.Destination {
		t.Fatal(r)
	}
	check("source", "new")
	check(q.Destination, "old")
	q.ConflictPolicy = ConflictRename
	r := dirCall(t, s, q, "")
	if r.Path != "folder/a.tar (1).gz" || r.Skipped || !r.Renamed {
		t.Fatal(r)
	}
	check(r.Path, "new")
	check(q.Destination, "old")
	dirCall(t, s, q, ErrNotFound)
	q.Path, q.ConflictPolicy = r.Path, ConflictOverwrite
	if r = dirCall(t, s, q, ""); r.Path != q.Destination || r.Skipped || r.Renamed {
		t.Fatal(r)
	}
	check(q.Destination, "new")
	dirCall(t, s, DirRequest{Op: DirDelete, Path: q.Destination}, "")
	dirCall(t, s, DirRequest{Op: DirDelete, Path: q.Destination}, ErrNotFound)
}

func TestDirJail(t *testing.T) {
	s, root := testDirService(t)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "safe"}, "")
	for _, path := range []string{"", ".", "./.", "../x", `..\x`, "safe/../x", "/abs", "C:relative",
		`Z:\outside`, `\\host\share`, "//host/share", `\\?\C:\outside`, `\root`} {
		dirCall(t, s, DirRequest{Op: DirDelete, Path: path, Recursive: true}, ErrPathOutsideRoot)
		dirCall(t, s, DirRequest{Op: DirRename, Path: "safe", Destination: path}, ErrPathOutsideRoot)
		dirCall(t, s, DirRequest{Op: DirMkdir, Path: path, Parents: true}, ErrPathOutsideRoot)
	}
	for _, path := range []string{"CON", "nul.txt", "safe/PRN", "AUX", "COM1", "Lpt1.x", "file:ads", "x\x00z", "nested/bad.", ".LANDREMOTE-part"} {
		dirCall(t, s, DirRequest{Op: DirMkdir, Path: path, Parents: true}, ErrInvalidName)
		dirCall(t, s, DirRequest{Op: DirList, Path: path}, ErrInvalidName)
	}
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: strings.Repeat("a/", 65), Parents: true}, ErrLimitExceeded)
	if r := dirCall(t, s, DirRequest{Op: DirList, Path: "."}, ""); len(r.Entries) != 1 || r.Entries[0].Name != "safe" {
		t.Fatal(r)
	}
	for _, name := range []string{"ordinary.txt", ".landremote-123.lrpart"} {
		if err := os.WriteFile(filepath.Join(root, "safe", name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dirCall(t, s, DirRequest{Op: DirDelete, Path: "safe", Recursive: true}, ErrInvalidName)
	dirCall(t, s, DirRequest{Op: DirRename, Path: "safe", Destination: "moved"}, ErrInvalidName)
	if r := dirCall(t, s, DirRequest{Op: DirList, Path: "safe"}, ""); len(r.Entries) != 1 || r.Entries[0].Name != "ordinary.txt" {
		t.Fatal(r)
	}
	if runtime.GOOS != "windows" {
		t.Run("Unix names unavailable to Windows", func(t *testing.T) {
			dirCall(t, s, DirRequest{Op: DirMkdir, Path: "tree/sub", Parents: true}, "")
			if err := os.WriteFile(filepath.Join(root, "tree", "sub", "NUL.txt"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			dirCall(t, s, DirRequest{Op: DirRename, Path: "tree", Destination: "moved"}, ErrInvalidName)
			dirCall(t, s, DirRequest{Op: DirDelete, Path: "tree", Recursive: true}, ErrInvalidName)
		})
		t.Run("Unix socket", testDirSocket)
	}
}

func testDirSocket(t *testing.T) {
	s, root := testDirService(t)
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "tree"}, "")
	socket := filepath.Join(root, "tree", "sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("local sockets unavailable: %v", err)
	}
	defer listener.Close()
	if err := os.WriteFile(filepath.Join(root, "source"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, q := range []DirRequest{
		{Op: DirDelete, Path: "tree/sock"},
		{Op: DirDelete, Path: "tree", Recursive: true},
		{Op: DirRename, Path: "tree", Destination: "moved"},
		{Op: DirRename, Path: "tree/sock", Destination: "other"},
		{Op: DirRename, Path: "source", Destination: "tree/sock", ConflictPolicy: ConflictOverwrite},
	} {
		dirCall(t, s, q, ErrPermissionDenied)
	}
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("socket removed or replaced", err)
	}
}

func TestDirSymlinkEscape(t *testing.T) {
	testDirLinkEscape(t, os.Symlink)
}

func testDirLinkEscape(t *testing.T, makeLink func(target, link string) error) {
	t.Helper()
	s, root := testDirService(t)
	outside := t.TempDir()
	dirCall(t, s, DirRequest{Op: DirMkdir, Path: "safe"}, "")
	if err := makeLink(outside, filepath.Join(root, "safe", "link")); err != nil {
		t.Skipf("link unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, q := range []DirRequest{
		{Op: DirList, Path: "safe/link"},
		{Op: DirMkdir, Path: "safe/link/new/child", Parents: true},
		{Op: DirDelete, Path: "safe/link/keep"},
		{Op: DirDelete, Path: "safe", Recursive: true},
		{Op: DirRename, Path: "safe", Destination: "moved"},
		{Op: DirRename, Path: "safe/link/keep", Destination: "other"},
		{Op: DirRename, Path: "safe", Destination: "safe/link/other"},
	} {
		dirCall(t, s, q, ErrPathOutsideRoot)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 || entries[0].Name() != "keep" {
		t.Fatal(entries, err)
	}
}

func TestDirListPagination(t *testing.T) {
	s, root := testDirService(t)
	var want []string
	for i := MaxDirPageSize + 25; i >= 0; i-- {
		name := fmt.Sprintf("%04d", i)
		if i >= MaxDirPageSize {
			name += strings.Repeat("&", 100)
		}
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
	}
	slices.Sort(want)
	q := DirRequest{Op: DirList, Limit: MaxDirEntries + 1}
	var got []string
	for {
		r := dirCall(t, s, q, "")
		if len(r.Entries) == 0 || len(r.Entries) > MaxDirPageSize {
			t.Fatal(len(r.Entries))
		}
		for _, entry := range r.Entries {
			got = append(got, entry.Name)
		}
		if r.NextOffset == 0 {
			break
		}
		if r.NextOffset <= q.Offset || r.NextOffset != len(got) {
			t.Fatal(r.NextOffset)
		}
		q.Offset = r.NextOffset
	}
	if !slices.Equal(got, want) {
		t.Fatal("lost, duplicated or unsorted entries")
	}
	if r := dirCall(t, s, DirRequest{Op: DirList, Limit: 2}, ""); len(r.Entries) != 2 || r.NextOffset != 2 {
		t.Fatal(r)
	}
	dirCall(t, s, DirRequest{Op: DirList, Offset: -1}, ErrLimitExceeded)
	dirCall(t, s, DirRequest{Op: DirList, Limit: -1}, ErrLimitExceeded)
	dirCall(t, s, DirRequest{Op: DirList, Offset: MaxDirEntries}, ErrLimitExceeded)
	if _, err := s.names(".", len(want)-1); !errors.Is(err, ErrLimitExceeded) {
		t.Fatal("scan budget ignored", err)
	}
}

func TestDirMalformedWire(t *testing.T) {
	s, _ := testDirService(t)
	b, err := EncodeDirRequest(DirRequest{RequestID: 7, Op: DirMkdir, Path: "target"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		nil, b[:len(b)-1], append(slices.Clone(b), '{', '}'),
		frame(OfferPage, 7, 0),
		bytes.ReplaceAll(b, []byte("mkdir"), []byte("unknown")),
		bytes.ReplaceAll(b, []byte("}"), []byte(`,"recursive":true}`)),
		bytes.ReplaceAll(b, []byte("}"), []byte(`,"typo":true}`)),
		bytes.ReplaceAll(b, []byte("}"), []byte(`,"conflictPolicy":null}`)),
	} {
		if _, err := s.Handle(bad); err == nil {
			t.Fatal("accepted malformed request", string(bad))
		}
	}
	if _, err := DecodeDirResponse(b); err == nil {
		t.Fatal("accepted request as response")
	}
	if r := dirCall(t, s, DirRequest{Op: DirList}, ""); len(r.Entries) != 0 {
		t.Fatal("malformed input changed disk")
	}
	for _, r := range []DirResponse{
		{Entries: []DirEntry{{Name: "../bad"}}}, {Path: "C:/../outside"},
		{Error: "unknown"}, {Error: ErrAlreadyExists, Renamed: true},
		{Path: "a", Skipped: true, Renamed: true}, {Skipped: true}, {Renamed: true},
		{Path: "a", Entries: []DirEntry{{Name: "b"}}},
		{Entries: []DirEntry{{Name: "a"}, {Name: "a"}}},
		{Entries: []DirEntry{{Name: "b"}, {Name: "a"}}},
		{NextOffset: 1}, {NextOffset: -1, Entries: []DirEntry{{Name: "a"}}},
		{NextOffset: 1, Entries: []DirEntry{{Name: "a"}, {Name: "b"}}},
		{NextOffset: MaxDirEntries, Entries: []DirEntry{{Name: "a"}}},
	} {
		b, err := encodeV2(DirResponseFrame, 7, r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeDirResponse(b); err == nil {
			t.Fatal("accepted malformed reply", r)
		}
	}
}

func checkDirListChildError(t *testing.T, cause error, skip bool) {
	t.Helper()
	s, root := testDirService(t)
	for _, name := range []string{"before", "locked", "readable"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out DirResponse
	err := s.list(".", DirRequest{}, &out, func(path string) (os.FileInfo, error) {
		if path == "locked" {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: cause}
		}
		return s.jail.fs.Lstat(path)
	})
	if !skip {
		if !errors.Is(err, cause) {
			t.Fatal("lost unexpected error", err)
		}
		return
	}
	if err != nil || len(out.Entries) != 2 || out.Entries[0].Name != "before" || out.Entries[1].Name != "readable" {
		t.Fatal(cause, err, out)
	}
}

func TestDirListChildErrors(t *testing.T) {
	checkDirListChildError(t, os.ErrPermission, true)
	checkDirListChildError(t, os.ErrNotExist, true)
	checkDirListChildError(t, os.ErrClosed, false)
}
