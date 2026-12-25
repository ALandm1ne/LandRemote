package winclipboard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

func localFileFixture(t *testing.T) (string, clipboardwire.Ref) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "example.txt")
	if err := os.WriteFile(path, []byte("a secret example"), 0600); err != nil {
		t.Fatal(err)
	}
	return path, clipboardwire.Ref{Origin: [16]byte{1}, Generation: 1, UpdateID: 1}
}

func TestLocalFileOfferMetadataOnly(t *testing.T) {
	path, id := localFileFixture(t)
	// Sharing rules deny file data access but allow metadata. Keep this
	// handle open until after the offer is made.
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_DATA, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{path}
	o, read, err := LocalFileOffer(t.Context(), id, paths, func() bool { return true })
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Entries) != 1 || o.OfferID != id {
		t.Fatal(o)
	}
	entry := o.Entries[0]
	if entry.Name != "example.txt" || entry.Size != 16 || entry.LastWriteTime == 0 || entry.Attributes == 0 || entry.Fingerprint != [32]byte{} {
		t.Fatal(entry)
	}
	paths[0] = "discarded"
	o.Entries[0].Size = 1
	req := clipboardwire.FileContentPullReq{OfferID: id, Offset: 2, Length: 6, RequestID: 1}
	dst := make([]byte, 6)
	if n, err := read(t.Context(), req, dst); n != 6 || err != nil || string(dst) != "secret" {
		t.Fatal(n, err, string(dst))
	}
}

func TestLocalFileOfferTree(t *testing.T) {
	path, id := localFileFixture(t)
	root := filepath.Join(filepath.Dir(path), "folder")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(sub, "example.txt")); err != nil {
		t.Fatal(err)
	}
	o, read, err := LocalFileOffer(t.Context(), id, []string{root}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Entries) != 3 || o.Entries[0].Name != "folder" || o.Entries[1].Name != "folder/sub" ||
		o.Entries[1].Attributes&clipboardwire.FileAttributeDirectory == 0 || o.Entries[2].Name != "folder/sub/example.txt" {
		t.Fatal(o)
	}
	req := clipboardwire.FileContentPullReq{OfferID: id, Length: 16, RequestID: 1}
	dst := make([]byte, 16)
	if n, err := read(t.Context(), req, dst); err == nil || n != 0 {
		t.Fatal("read directory")
	}
	req.FileIndex = 2
	if n, err := read(t.Context(), req, dst); err != nil || n != 16 || string(dst) != "a secret example" {
		t.Fatal(n, err, string(dst))
	}
}

func TestLocalFileOfferRejectsStaleAndInvalidReads(t *testing.T) {
	path, id := localFileFixture(t)
	allowed := true
	gate := func() bool { return allowed }
	o, read, err := LocalFileOffer(t.Context(), id, []string{path}, gate)
	if err != nil {
		t.Fatal(err)
	}
	req := clipboardwire.FileContentPullReq{OfferID: id, Length: 6, RequestID: 1}
	deny := func(r clipboardwire.FileContentPullReq, size int) {
		t.Helper()
		dst := make([]byte, size)
		if n, err := read(t.Context(), r, dst); err == nil || n != 0 || !bytes.Equal(dst, make([]byte, size)) {
			t.Fatal("unexpected file access", r, n, err)
		}
	}
	o.Entries[0].Size = 2048
	deny(req, 7)
	bad := req
	bad.Offset = 11
	deny(bad, 6)
	bad = req
	bad.FileIndex++
	deny(bad, 6)
	bad = req
	bad.OfferID.Generation++
	deny(bad, 6)
	bad = req
	bad.OfferID.UpdateID++
	deny(bad, 6)
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := read(canceled, req, make([]byte, 6)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	allowed = false
	deny(req, 6)
	if _, _, err := LocalFileOffer(t.Context(), id, []string{path}, gate); !errors.Is(err, ErrPaused) {
		t.Fatal("denied copy", err)
	}
	allowed = true
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("a secret changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	deny(req, 6)
}

func TestLocalFileOfferRejectsSameSizeEdit(t *testing.T) {
	path, id := localFileFixture(t)
	// Separate the copy and the edit even on a coarse filesystem clock.
	// Seed FILE_BASIC_INFO.ChangeTime to a fixed, earlier value.
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_WRITE_ATTRIBUTES, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var basic [40]byte
	le.PutUint64(basic[24:], 132537600000000000)
	err = windows.SetFileInformationByHandle(h, windows.FileBasicInfo, &basic[0], uint32(len(basic)))
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	_, read, err := LocalFileOffer(t.Context(), id, []string{path}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("a secret changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	req := clipboardwire.FileContentPullReq{OfferID: id, Length: 16, RequestID: 1}
	if n, err := read(t.Context(), req, make([]byte, 16)); n != 0 || err == nil {
		t.Fatal("read a changed file")
	}
}

func TestLocalFileOfferRejectsUnsafePaths(t *testing.T) {
	path, id := localFileFixture(t)
	deny := func(paths ...string) {
		t.Helper()
		o, read, err := LocalFileOffer(t.Context(), id, paths, func() bool { return true })
		if err == nil || read != nil || len(o.Entries) != 0 {
			t.Fatal("unsafe group was offered", o, err)
		}
	}
	deny(path, path)
	for _, p := range []string{"", "relative", "C:\\", "\\\\server\\share\\x", "\\\\?\\" + path,
		path + ":stream", filepath.Dir(path) + "\\..\\child", path + "\\.", path + "\x00"} {
		deny(p)
	}
	if err := os.Link(path, path+".alias"); err != nil {
		t.Skip("hard links unavailable", err)
	}
	deny(path)
	deny(path + ".alias")
}

func TestLocalFileOfferRejectsReparseSubstitution(t *testing.T) {
	path, id := localFileFixture(t)
	root := filepath.Dir(path)
	alias := filepath.Join(root, "alias")
	inner := filepath.Join(alias, "inner")
	if err := os.MkdirAll(inner, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(inner, filepath.Base(path))
	if err := os.Rename(path, p); err != nil {
		t.Fatal(err)
	}
	gate := func() bool { return true }
	_, read, err := LocalFileOffer(t.Context(), id, []string{p}, gate)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.Rename(alias, outside); err != nil {
		t.Fatal(err)
	}
	if err := clipboardTestJunction(outside, alias); err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{alias, inner, p} {
		if _, _, err := LocalFileOffer(t.Context(), id, []string{unsafe}, gate); err == nil {
			t.Fatal("accepted reparse point", unsafe)
		}
	}
	req := clipboardwire.FileContentPullReq{OfferID: id, Length: 6, RequestID: 1}
	if n, err := read(t.Context(), req, make([]byte, 6)); n != 0 || err == nil {
		t.Fatal("read a file beneath a substituted reparse point")
	}
}

// Set a junction in the test directory without requiring symlink privileges.
func clipboardTestJunction(target, link string) error {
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
		buf = le.AppendUint16(buf, unit)
	}
	le.PutUint32(buf, windows.IO_REPARSE_TAG_MOUNT_POINT)
	le.PutUint16(buf[4:], uint16(len(buf)-8))
	le.PutUint16(buf[10:], uint16(len(substitute)*2-2))
	le.PutUint16(buf[12:], uint16(len(substitute)*2))
	le.PutUint16(buf[14:], uint16(len(display)*2-2))
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
}

func TestLocalFileDeadlineAndIdentity(t *testing.T) {
	path, id := localFileFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), clipboardwire.FileRequestTimeout)
	defer cancel()
	gate := func() bool { return true }
	c := Content{LocalPaths: []string{path}, identity: &fileCopyIdentity{seq: 1}}
	_, read, err := c.LocalFileOffer(ctx, id, gate)
	if err != nil {
		t.Fatal(err)
	}
	req := clipboardwire.FileContentPullReq{OfferID: id, RequestID: 1, Offset: 2, Length: 6}
	buf := make([]byte, 6)
	if n, err := read(ctx, req, buf); n != 6 || err != nil || string(buf) != "secret" {
		t.Fatal(n, err)
	}
	if !c.identity.sameSource(gate) {
		t.Fatal("ordinary read changed identity")
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if c.identity.sameSource(gate) {
		t.Fatal("modified same path survived")
	}
	if _, err := read(ctx, req, buf); !errors.Is(err, clipboardwire.ErrFileStale) {
		t.Fatal(err)
	}
}

func TestLocalFileCancelToOLE(t *testing.T) {
	for _, tc := range []struct {
		name string
		code clipboardwire.Code
		hr   windows.Handle
	}{
		{"busy", clipboardwire.CodeBusy, windows.STG_E_READFAULT},
		{"modified", clipboardwire.CodeStale, windows.STG_E_REVERTED},
		{"denied", clipboardwire.CodeDenied, windows.STG_E_REVERTED},
		{"unsupported", clipboardwire.CodeUnsupported, windows.STG_E_READFAULT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, id := localFileFixture(t)
			host, viewer := fileTestManager(t), fileTestManager(t)
			allowed := true
			o, read, err := LocalFileOffer(t.Context(), id, []string{path}, func() bool { return allowed })
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "busy":
				name, _ := windows.UTF16PtrFromString(path)
				h, err := windows.CreateFile(name, windows.FILE_READ_DATA, 0, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer windows.CloseHandle(h)
			case "modified":
				if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			case "denied":
				allowed = false
			case "unsupported":
				read = func(context.Context, clipboardwire.FileContentPullReq, []byte) (int, error) { return 0, ErrUnsupported }
			}
			if _, err := host.OfferLocal(t.Context(), o, time.Minute, read); err != nil {
				t.Fatal(err)
			}
			client := fileLoopback(host)
			codes := make(chan clipboardwire.Code, 1)
			source := filePullFunc(func(ctx context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
				data, err := client.Pull(ctx, r)
				if e, ok := err.(clipboardwire.FileCancelError); ok {
					codes <- clipboardwire.Code(e)
				}
				return data, err
			})
			if err := viewer.InstallRemote(t.Context(), o, time.Minute, source, nil); err != nil {
				t.Fatal(err)
			}
			s, err := viewer.Open(t.Context(), id, 0)
			if err != nil {
				t.Fatal(err)
			}
			f := &oleFiles{manager: viewer, id: id, allowed: func() bool { return true }}
			obj := f.object(s)
			defer obj.release()
			var b byte
			var n uint32
			if hr := obj.read(&b, 1, &n); hr != tc.hr || n != 0 {
				t.Fatalf("hr=%#x n=%d", hr, n)
			}
			select {
			case code := <-codes:
				if code != tc.code {
					t.Fatalf("code=%d", code)
				}
			default:
				t.Fatal("no peer cancellation")
			}
			if f.current() != (tc.hr == windows.STG_E_READFAULT) {
				t.Fatal("wrong lease state")
			}
		})
	}
	if fileReadError(windows.ERROR_LOCK_VIOLATION) != clipboardwire.ErrFileBusy ||
		fileReadError(windows.STATUS_OBJECT_PATH_NOT_FOUND) != clipboardwire.ErrFileStale {
		t.Fatal("wrong native classification")
	}
}
