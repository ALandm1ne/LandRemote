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

func (d directory) closeWith(closePin func(windows.Handle) error) error {
	var err error
	for i := len(d) - 1; i >= 0; i-- {
		if e := closePin(d[i]); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

func (d directory) close() { _ = d.closeWith(windows.CloseHandle) }

func (d directory) last() windows.Handle { return d[len(d)-1] }

// Pin each ancestor against rename and check the opened object, then perform
// create/rename/delete by handle. Never follow a peer-selected path at commit.
func pin(dir string) (directory, error) {
	return pinWithAccess(dir, windows.FILE_READ_ATTRIBUTES)
}

func pinWithAccess(dir string, access uint32) (directory, error) {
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
		h, e := nativeOpen(parent, name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE)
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
	user   *UserContext
	dir    directory
	file   *os.File
	base   string
	ticket *DiskRouteTicket // non-nil when dir belongs to the group, not this file

	dispose   func(windows.Handle) error
	closePin  func(windows.Handle) error
	closeFile func(*os.File) error
}

func (s Store) Create(dir string, f transfer.OfferFile) (*transfer.Incoming, error) {
	t, err := s.createTemp(dir, f)
	if err != nil {
		return nil, err
	}
	return transfer.NewIncoming(t, f.Size), nil
}

func (s Store) createTemp(dir string, f transfer.OfferFile) (out *temp, err error) {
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
		out, e = s.openTemp(d, dir, f)
		if e != nil {
			d.close()
		}
		return e
	})
	return
}

func (s Store) openTemp(d directory, dir string, f transfer.OfferFile) (*temp, error) {
	var random [16]byte
	rand.Read(random[:])
	name := ".landremote-part-" + hex.EncodeToString(random[:]) + ".tmp"
	h, e := nativeOpen(d.last(), name, windows.FILE_GENERIC_WRITE|windows.DELETE, 0, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE)
	if e != nil {
		return nil, e
	}
	return &temp{
		user: s.User, dir: d, file: os.NewFile(uintptr(h), filepath.Join(dir, name)), base: f.Name,
		dispose: markForDeletion, closePin: windows.CloseHandle, closeFile: (*os.File).Close,
	}, nil
}

func (t *temp) Write(p []byte) (n int, err error) {
	err = WithUserImpersonation(t.user, func() (e error) {
		if t.ticket != nil {
			n, e = t.ticket.write(t, p)
			return e
		}
		n, e = t.file.Write(p)
		return e
	})
	return
}

func (t *temp) close() error {
	file, pins := t.file, t.dir
	t.file, t.dir = nil, nil
	if t.ticket != nil {
		pins = nil
	}
	err := t.closeFile(file)
	if err = errors.Join(err, pins.closeWith(t.closePin)); err != nil {
		return errors.Join(transfer.ErrTempClose, err)
	}
	return nil
}

func markForDeletion(h windows.Handle) error {
	var del byte = 1
	var io windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(h, &io, &del, 1, windows.FileDispositionInformation)
}

func (t *temp) Abort() error {
	if t.file == nil {
		return nil
	}
	return WithUserImpersonation(t.user, func() error {
		if e := t.dispose(windows.Handle(t.file.Fd())); e != nil {
			return e
		}
		return t.close()
	})
}

// Only the disposition needs impersonation. Releasing our handles must
// also work when the token is unavailable and the callback never runs.
func (t *temp) TerminalAbort() error {
	if t.file == nil {
		return nil
	}
	err := WithUserImpersonation(t.user, func() error {
		return t.dispose(windows.Handle(t.file.Fd()))
	})
	if err != nil {
		err = errors.Join(transfer.ErrTempUnremoved, err)
	}
	return errors.Join(err, t.close())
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
			if t.ticket != nil {
				moveErr = t.ticket.publish(t, n)
			} else {
				moveErr = t.rename(n)
			}
			return errors.Is(moveErr, windows.STATUS_OBJECT_NAME_COLLISION)
		})
		if e != nil {
			return e
		}
		if moveErr != nil {
			name = ""
			return moveErr
		}
		return t.close()
	})
	return
}
