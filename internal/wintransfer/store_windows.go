//go:build windows

package wintransfer

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/transfer"
)

type Store struct{ User *UserContext }

func (s Store) Resolve(o transfer.Offer) (string, error) {
	var dir string
	err := WithUserImpersonation(s.User, func() (e error) {
		switch o.TargetKind {
		case transfer.Explicit:
			dir = o.DestDir
		case transfer.Drop:
			var point *dropPoint
			if o.HasDropPoint {
				point = &dropPoint{o.DropX, o.DropY}
			}
			// Legacy offers carry no revision or OLE agent. Only return a
			// checked directory, even if no point was supplied.
			target, err := s.User.resolveDrop(point, false, true)
			dir = target.Dir
			return err
		case transfer.Downloads, transfer.Clipboard:
			dir, e = s.User.token.KnownFolderPath(windows.FOLDERID_Downloads, 0)
		default:
			return errors.New("unknown destination")
		}
		if e != nil {
			return e
		}
		return CheckNoReparsePointEscape(dir)
	})
	return dir, err
}

func nativeOpen(parent windows.Handle, name string, access, share, disposition, options uint32) (windows.Handle, error) {
	n, e := windows.NewNTUnicodeString(name)
	if e != nil {
		return 0, e
	}
	a := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE}
	if parent != 0 {
		a.Attributes |= windows.OBJ_DONT_REPARSE
	}
	a.Length = uint32(unsafe.Sizeof(a))
	var h windows.Handle
	var io windows.IO_STATUS_BLOCK
	e = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &a, &io, nil, windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	return h, e
}

type directory []windows.Handle

func (d directory) close() {
	for i := len(d) - 1; i >= 0; i-- {
		windows.CloseHandle(d[i])
	}
}

func (d directory) last() windows.Handle { return d[len(d)-1] }

// Pin each ancestor against rename and check the opened object, then perform
// create/rename/delete by handle. Never follow a peer-selected path at commit.
func pin(dir string) (directory, error) {
	dir = filepath.FromSlash(dir)
	if len(dir) < 3 || dir[1:3] != ":\\" || !((dir[0] >= 'a' && dir[0] <= 'z') || (dir[0] >= 'A' && dir[0] <= 'Z')) {
		return nil, errors.New("destination requires local drive path")
	}
	root := dir[:3]
	ptr, _ := windows.UTF16PtrFromString(root)
	switch windows.GetDriveType(ptr) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
	default:
		return nil, errors.New("destination drive is not local")
	}
	names := []string{"\\??\\" + root}
	if rest := strings.TrimSuffix(dir[3:], "\\"); rest != "" {
		for _, n := range strings.Split(rest, "\\") {
			if e := transfer.ValidateFileName(n); e != nil {
				return nil, e
			}
			names = append(names, n)
		}
	}
	var d directory
	var parent windows.Handle
	for _, name := range names {
		h, e := nativeOpen(parent, name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE)
		if e != nil {
			d.close()
			return nil, &os.PathError{Op: "pin directory", Path: name, Err: e}
		}
		d = append(d, h)
		var info windows.ByHandleFileInformation
		e = windows.GetFileInformationByHandle(h, &info)
		if e != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			d.close()
			return nil, errors.Join(e, errors.New("unsafe destination directory"))
		}
		parent = h
	}
	return d, nil
}

func CheckNoReparsePointEscape(dir string) error {
	d, e := pin(dir)
	d.close()
	return e
}

type temp struct {
	user *UserContext
	dir  directory
	file *os.File
	base string
}

func (s Store) Create(dir string, f transfer.OfferFile) (out *transfer.Incoming, err error) {
	if e := transfer.ValidateFileName(f.Name); e != nil {
		return nil, e
	}
	if f.Size < 0 {
		return nil, errors.New("negative size")
	}
	err = WithUserImpersonation(s.User, func() error {
		d, e := pin(dir)
		if e != nil {
			return e
		}
		var random [16]byte
		rand.Read(random[:])
		name := ".landremote-part-" + hex.EncodeToString(random[:]) + ".tmp"
		h, e := nativeOpen(d.last(), name, windows.FILE_GENERIC_WRITE|windows.DELETE, 0, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE)
		if e != nil {
			d.close()
			return e
		}
		out = transfer.NewIncoming(&temp{s.User, d, os.NewFile(uintptr(h), filepath.Join(dir, name)), f.Name}, f.Size)
		return nil
	})
	return
}

func (t *temp) Write(p []byte) (n int, err error) {
	err = WithUserImpersonation(t.user, func() (e error) {
		n, e = t.file.Write(p)
		return e
	})
	return
}

func (t *temp) close() error {
	e := t.file.Close()
	t.dir.close()
	t.dir = nil
	t.file = nil
	return e
}

func (t *temp) Abort() error {
	if t.file == nil {
		return nil
	}
	return WithUserImpersonation(t.user, func() error {
		var del byte = 1
		var io windows.IO_STATUS_BLOCK
		if e := windows.NtSetInformationFile(windows.Handle(t.file.Fd()), &io, &del, 1, windows.FileDispositionInformation); e != nil {
			return e
		}
		return t.close()
	})
}

type renameInfo struct {
	replace uint32
	root    windows.Handle
	length  uint32
	name    uint16
}

func (t *temp) rename(name string) error {
	chars, e := windows.UTF16FromString(name)
	if e != nil {
		return e
	}
	chars = chars[:len(chars)-1]
	var layout renameInfo
	b := make([]byte, int(unsafe.Offsetof(layout.name))+2*len(chars)+int(unsafe.Sizeof(layout)))
	ri := (*renameInfo)(unsafe.Pointer(&b[0]))
	ri.root = t.dir.last()
	ri.length = uint32(2 * len(chars))
	copy(unsafe.Slice(&ri.name, len(chars)), chars)
	var io windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(windows.Handle(t.file.Fd()), &io, &b[0], uint32(len(b)), windows.FileRenameInformation)
}

func (t *temp) Publish() (name string, err error) {
	err = WithUserImpersonation(t.user, func() error {
		if e := t.file.Sync(); e != nil {
			return e
		}
		var moveErr error
		var e error
		name, e = transfer.UniqueFileName(t.base, func(n string) bool {
			moveErr = t.rename(n)
			return errors.Is(moveErr, windows.STATUS_OBJECT_NAME_COLLISION)
		})
		if e != nil {
			return e
		}
		if moveErr != nil {
			return moveErr
		}
		return t.close()
	})
	return
}
