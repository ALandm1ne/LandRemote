package transfer

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func unsafeLink(info os.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return info.Mode()&os.ModeSymlink != 0 || ok && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func singleLink(f *os.File, _ os.FileInfo) bool {
	var data syscall.ByHandleFileInformation
	return syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &data) == nil && data.NumberOfLinks == 1
}

type movableKind uint8

const (
	movableEntry movableKind = iota
	movablePartial
	movableCheckpoint
)

// Open one component relative to a pinned parent. Keep DELETE access on
// partials from creation through publication so a second process cannot
// replace or modify the bytes between verification and the rename.
func (j *JailRoot) openMovable(path string, kind movableKind, create bool) (*os.File, error) {
	parent, err := j.fs.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	name, err := windows.NewNTUnicodeString(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()), ObjectName: name,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	access := uint32(windows.DELETE | windows.SYNCHRONIZE | windows.FILE_READ_ATTRIBUTES)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
	disposition := uint32(windows.FILE_OPEN)
	if kind != movableEntry {
		access |= windows.FILE_GENERIC_READ
		if kind == movablePartial {
			access |= windows.FILE_GENERIC_WRITE
		}
		options |= windows.FILE_NON_DIRECTORY_FILE
		share = windows.FILE_SHARE_READ
	}
	if create {
		disposition = windows.FILE_CREATE
	}
	var h windows.Handle
	err = windows.NtCreateFile(&h, access, &attrs, &windows.IO_STATUS_BLOCK{}, nil,
		windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options, 0, 0)
	if err != nil {
		return nil, ntError(err)
	}
	f := os.NewFile(uintptr(h), path)
	info, err := f.Stat()
	if err != nil || unsafeLink(info) {
		f.Close()
		return nil, ErrPathOutsideRoot
	}
	return f, nil
}

func deletePinned(f *os.File) error {
	remove := byte(1)
	return ntError(windows.NtSetInformationFile(windows.Handle(f.Fd()), &windows.IO_STATUS_BLOCK{},
		&remove, 1, windows.FileDispositionInformation))
}

func ntError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// FileRenameInformation supports an exact replace flag and a destination
// directory handle, including on volumes without hard links.
func (j *JailRoot) renameHandle(f *os.File, to string, overwrite bool) error {
	parent, err := j.fs.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer parent.Close()
	name, err := windows.UTF16FromString(filepath.Base(to))
	if err != nil {
		return err
	}
	var info struct {
		replace uint32
		parent  windows.Handle
		length  uint32
		name    [256]uint16 // validated components contain at most 240 UTF-8 bytes
	}
	if overwrite {
		info.replace = 1
	}
	info.parent = windows.Handle(parent.Fd())
	info.length = uint32(2 * copy(info.name[:], name[:len(name)-1]))
	err = windows.NtSetInformationFile(windows.Handle(f.Fd()), &windows.IO_STATUS_BLOCK{},
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Offsetof(info.name))+info.length, windows.FileRenameInformation)
	return ntError(err)
}

func (j *JailRoot) moveExclusive(from, to string) error {
	f, err := j.openMovable(from, movableEntry, false)
	if err != nil {
		return err
	}
	defer f.Close()
	return j.renameHandle(f, to, false)
}

func (p *partial) openFile(create bool) (*os.File, error) {
	return p.dir.openMovable(p.name, movablePartial, create)
}

func (p *partial) publish(name string, overwrite bool) error {
	return p.dir.renameHandle(p.file, name, overwrite)
}
