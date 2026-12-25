package winclipboard

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

// LocalFileOffer runs in the interactive endpoint, including the Medium IL
// clipboard agent. No paths or handles are handed to its privileged parent.
// The caller must keep the grant alive only for the lifetime of this copy.
func LocalFileOffer(ctx context.Context, id clipboardwire.Ref, paths []string, allowed func() bool) (clipboardwire.FileOffer, clipboardwire.ReadFileRange, error) {
	return (Content{LocalPaths: paths}).LocalFileOffer(ctx, id, allowed)
}

// Bind revalidation to the exact metadata used by the async file offer.
func (c Content) LocalFileOffer(ctx context.Context, id clipboardwire.Ref, allowed func() bool) (clipboardwire.FileOffer, clipboardwire.ReadFileRange, error) {
	paths := c.LocalPaths
	if len(paths) == 0 || len(paths) > clipboardwire.MaxFileEntries || allowed == nil {
		return clipboardwire.FileOffer{}, nil, ErrUnsupported
	}
	gate := func() bool { return ctx.Err() == nil && allowed() }
	group := localFiles{offer: clipboardwire.FileOffer{OfferID: id}, allowed: gate}
	var roots []localFile
	for _, path := range paths {
		index := len(group.files)
		err := withFileParent(path, gate, func(parent windows.Handle, name string) error {
			return group.add(parent, name, path, name)
		})
		if err != nil {
			return clipboardwire.FileOffer{}, nil, err
		}
		roots = append(roots, group.files[index])
	}
	if !gate() {
		return clipboardwire.FileOffer{}, nil, ErrPaused
	}
	if err := group.offer.Validate(); err != nil {
		return clipboardwire.FileOffer{}, nil, err
	}
	if identity := c.identity; identity != nil {
		identity.mu.Lock()
		identity.sameSource = func(allowed func() bool) bool {
			for _, root := range roots {
				err := withFileParent(root.path, allowed, func(parent windows.Handle, name string) error {
					h, info, err := openClipboardFile(parent, name, 0, 0)
					if err != nil {
						return err
					}
					windows.CloseHandle(h)
					if info != root.info {
						return clipboardwire.ErrFileStale
					}
					return nil
				})
				if err != nil {
					return false
				}
			}
			return true
		}
		identity.mu.Unlock()
	}
	// Keep the reader's index table immutable even if the caller edits its copy.
	o := group.offer
	o.Entries = slices.Clone(o.Entries)
	return o, group.read, nil
}

type localFiles struct {
	allowed func() bool
	offer   clipboardwire.FileOffer
	files   []localFile
}

type localFile struct {
	path string
	info clipboardFileIdentity
}

type clipboardFileIdentity struct {
	windows.ByHandleFileInformation
	changeTime int64
}

// Resolve the parent relative to a local drive handle with OBJ_DONT_REPARSE.
// Pin it against rename and open each child by handle. Reject unsafe path
// components before any path cleaning, including the ones above the offer.
func withFileParent(path string, allowed func() bool, visit func(windows.Handle, string) error) error {
	if !allowed() {
		return ErrPaused
	}
	if len(path) < 4 || path[1:3] != ":\\" || !((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) {
		return ErrUnsupported
	}
	parts := strings.Split(path[3:], "\\")
	if len(parts) > clipboardwire.MaxFileEntries {
		return ErrUnsupported
	}
	for _, part := range parts {
		if strings.Contains(part, "/") || clipboardwire.ValidateFileDescriptors([]clipboardwire.FileDescriptorEntry{{Name: part}}) != nil {
			return ErrUnsupported
		}
	}
	root, _ := windows.UTF16PtrFromString(path[:3])
	switch windows.GetDriveType(root) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
	default:
		return ErrUnsupported
	}
	drive, _, err := openClipboardFile(0, "\\??\\"+path[:3], 0, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(drive)
	parent := drive
	if len(parts) > 1 {
		parent, _, err = openClipboardFile(drive, strings.Join(parts[:len(parts)-1], "\\"), 0, windows.FILE_DIRECTORY_FILE)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(parent)
	}
	return visit(parent, parts[len(parts)-1])
}

func openClipboardFile(parent windows.Handle, name string, access, options uint32) (windows.Handle, clipboardFileIdentity, error) {
	var info clipboardFileIdentity
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, info, err
	}
	a := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE}
	a.Length = uint32(unsafe.Sizeof(a))
	if parent != 0 {
		a.Attributes |= windows.OBJ_DONT_REPARSE
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
	if options == windows.FILE_NON_DIRECTORY_FILE {
		// Deny writers during a range read. Use overlapped I/O so cancellation
		// can interrupt a pending ReadAt on this private handle.
		share = windows.FILE_SHARE_READ
	} else {
		options |= windows.FILE_SYNCHRONOUS_IO_NONALERT
	}
	options |= windows.FILE_OPEN_REPARSE_POINT
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &a,
		&windows.IO_STATUS_BLOCK{}, nil, windows.FILE_ATTRIBUTE_NORMAL, share, windows.FILE_OPEN, options, 0, 0)
	if err != nil {
		return 0, info, err
	}
	info, err = clipboardFileInfo(h)
	if err != nil {
		windows.CloseHandle(h)
		return 0, info, err
	}
	return h, info, nil
}

func clipboardFileInfo(h windows.Handle) (clipboardFileIdentity, error) {
	var info clipboardFileIdentity
	if err := windows.GetFileInformationByHandle(h, &info.ByHandleFileInformation); err != nil {
		return info, err
	}
	const unsafeAttrs = windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_DEVICE |
		windows.FILE_ATTRIBUTE_OFFLINE | windows.FILE_ATTRIBUTE_RECALL_ON_OPEN | windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS
	if info.FileAttributes&unsafeAttrs != 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 && info.NumberOfLinks != 1 {
		return info, ErrUnsupported
	}
	// Reads can change access time. Compare all other fields, including
	// volume, file index, creation time, attributes, size and last write.
	info.LastAccessTime = windows.Filetime{}
	// FILE_BASIC_INFO also exposes metadata changes, e.g. a same-size
	// overwrite followed by restoration of the original last-write time.
	var basic struct {
		created, accessed, written, changed int64
		attributes, padding                 uint32
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return info, err
	}
	info.changeTime = basic.changed
	return info, nil
}

func (g *localFiles) add(parent windows.Handle, name, path, relative string) error {
	if !g.allowed() {
		return ErrPaused
	}
	if len(g.files) >= clipboardwire.MaxFileEntries || strings.ContainsAny(name, "/\\") ||
		clipboardwire.ValidateFileDescriptors([]clipboardwire.FileDescriptorEntry{{Name: relative}}) != nil {
		return ErrUnsupported
	}
	h, info, err := openClipboardFile(parent, name, 0, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	const attrs = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM |
		windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_ARCHIVE | windows.FILE_ATTRIBUTE_NORMAL
	entry := clipboardwire.FileDescriptorEntry{
		Name: relative, Attributes: info.FileAttributes & attrs,
		LastWriteTime: uint64(info.LastWriteTime.HighDateTime)<<32 | uint64(info.LastWriteTime.LowDateTime),
	}
	dir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if !dir {
		entry.Size = int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	}
	g.offer.Entries = append(g.offer.Entries, entry)
	g.files = append(g.files, localFile{path, info})
	if !dir {
		return nil
	}
	// Only directories get list access. FILE_LIST_DIRECTORY is the same
	// access bit as FILE_READ_DATA on regular files.
	d, current, err := openClipboardFile(parent, name, windows.FILE_LIST_DIRECTORY, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(d), "clipboard directory")
	defer f.Close()
	if !g.allowed() {
		return ErrPaused
	}
	if current != info {
		return clipboardwire.ErrFileStale
	}
	remaining := clipboardwire.MaxFileEntries - len(g.files)
	names, err := f.Readdirnames(remaining + 1)
	if err != nil && !errors.Is(err, io.EOF) || len(names) > remaining {
		return ErrUnsupported
	}
	for _, child := range names {
		if err := g.add(d, child, path+"\\"+child, relative+"/"+child); err != nil {
			return err
		}
	}
	return nil
}

// NtCreateFile returns NTSTATUS, whereas ReadAt may wrap a Win32
// error in a PathError. Never propagate path-bearing errors to diagnostics.
func fileReadError(err error) error {
	var status windows.NTStatus
	if errors.As(err, &status) {
		err = status.Errno()
	}
	switch {
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION), errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return clipboardwire.ErrFileBusy
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND), errors.Is(err, windows.ERROR_PATH_NOT_FOUND):
		return clipboardwire.ErrFileStale
	case errors.Is(err, io.EOF):
		return io.ErrUnexpectedEOF
	case errors.Is(err, os.ErrDeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrPaused), errors.Is(err, clipboardwire.ErrFileStale), errors.Is(err, io.ErrUnexpectedEOF):
		return err
	default:
		return ErrUnsupported
	}
}

func (g *localFiles) read(ctx context.Context, req clipboardwire.FileContentPullReq, dst []byte) (int, error) {
	if req.ValidateFor(g.offer) != nil || len(dst) != int(req.Length) {
		return 0, clipboardwire.FileCancelError(clipboardwire.CodeInvalid)
	}
	src := g.files[req.FileIndex]
	gate := func() bool { return ctx.Err() == nil && g.allowed() }
	err := withFileParent(src.path, gate, func(parent windows.Handle, name string) error {
		if !gate() {
			return ErrPaused
		}
		h, info, err := openClipboardFile(parent, name, windows.FILE_READ_DATA, windows.FILE_NON_DIRECTORY_FILE)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(h), "clipboard file")
		defer f.Close()
		if !gate() {
			return ErrPaused
		}
		if info != src.info {
			return clipboardwire.ErrFileStale
		}
		// A non-pollable handle cannot reliably interrupt a pending
		// ReadAt on Close. Fail before submitting I/O if deadlines are unsupported.
		deadline, _ := ctx.Deadline()
		if err := f.SetReadDeadline(deadline); err != nil {
			return err
		}
		stop := context.AfterFunc(ctx, func() { _ = f.Close() })
		n, err := f.ReadAt(dst, req.Offset)
		if !stop() {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if n != len(dst) {
			return io.ErrUnexpectedEOF
		}
		after, err := clipboardFileInfo(h)
		if err != nil {
			return err
		}
		if !gate() {
			return ErrPaused
		}
		if after != src.info {
			return clipboardwire.ErrFileStale
		}
		return nil
	})
	if err != nil {
		clear(dst)
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fileReadError(err)
	}
	return len(dst), nil
}
