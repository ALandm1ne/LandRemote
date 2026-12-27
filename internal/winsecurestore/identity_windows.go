package winsecurestore

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
)

type FileIdentity struct {
	VolumeSerialNumber uint32 `json:"volume_serial"`
	FileIndexHigh      uint32 `json:"file_index_high"`
	FileIndexLow       uint32 `json:"file_index_low"`
}

// ManagedIdentity zero-extends the NTFS 64-bit index into the 128-bit
// lowercase hexadecimal slot used by the portable on-disk format.
func (id FileIdentity) ManagedIdentity() managedstate.FileIdentity {
	return managedstate.FileIdentity{VolumeSerial: uint64(id.VolumeSerialNumber),
		FileID: fmt.Sprintf("%032x", uint64(id.FileIndexHigh)<<32|uint64(id.FileIndexLow))}
}

func (id FileIdentity) compare(b FileIdentity) int {
	return cmp.Or(cmp.Compare(id.VolumeSerialNumber, b.VolumeSerialNumber),
		cmp.Compare(id.FileIndexHigh, b.FileIndexHigh), cmp.Compare(id.FileIndexLow, b.FileIndexLow))
}

type ObjectKind uint8

const (
	Directory ObjectKind = iota + 1
	File
	MachineLock
)

type ObjectIdentity struct {
	File FileIdentity `json:"file"`
	Kind ObjectKind   `json:"kind"`
}

// VerifiedObject deliberately offers no Handle, Fd, Reopen or Duplicate.
type VerifiedObject interface {
	Identity() ObjectIdentity
	Close() error
}

type object struct {
	h         windows.Handle
	id        ObjectIdentity
	closeOnce sync.Once
	closeErr  error
}

func (o *object) Identity() ObjectIdentity { return o.id }

func (o *object) Close() error {
	o.closeOnce.Do(func() { o.closeErr = windows.CloseHandle(o.h) })
	return o.closeErr
}

func identify(h windows.Handle, kind ObjectKind) (ObjectIdentity, error) {
	var zero ObjectIdentity
	typ, err := windows.GetFileType(h)
	if err != nil || typ != windows.FILE_TYPE_DISK {
		return zero, errors.Join(ErrUntrusted, err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return zero, err
	}
	attr := info.FileAttributes
	if kind < Directory || kind > MachineLock ||
		attr&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(attr&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != (kind == Directory) ||
		info.NumberOfLinks != 1 || info.FileIndexHigh|info.FileIndexLow == 0 {
		return zero, ErrUntrusted
	}
	return ObjectIdentity{
		File: FileIdentity{info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow},
		Kind: kind,
	}, nil
}

func (o *object) recheck() error {
	if o == nil {
		return fs.ErrClosed
	}
	id, err := identify(o.h, o.id.Kind)
	if err != nil || id != o.id {
		return errors.Join(ErrUntrusted, err)
	}
	return verifyACL(o.h, o.id.Kind)
}
