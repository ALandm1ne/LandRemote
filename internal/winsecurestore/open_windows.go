package winsecurestore

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	sharePinned = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE // never share delete
	dirRead     = windows.FILE_TRAVERSE | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE
	fileRead    = windows.FILE_GENERIC_READ
	fileWrite   = fileRead | windows.FILE_GENERIC_WRITE
)

func ntError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// ntChild opens exactly one component, relative to the live parent HANDLE.
// The native equivalent of SECURITY_ATTRIBUTES is OBJECT_ATTRIBUTES with
// the final SecurityDescriptor and OBJ_INHERIT clear. Creation is exclusive.
func ntChild(parent *object, name string, kind ObjectKind, access, share uint32, sd *windows.SECURITY_DESCRIPTOR) (*object, error) {
	if parent == nil || parent.id.Kind != Directory || !filepathLeaf(name) {
		return nil, fs.ErrInvalid
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		RootDirectory:      parent.h,
		ObjectName:         n,
		Attributes:         windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		SecurityDescriptor: sd,
	}
	oa.Length = uint32(unsafe.Sizeof(oa))
	disposition := uint32(windows.FILE_OPEN)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if sd != nil {
		disposition = windows.FILE_CREATE
	}
	if kind == Directory {
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
		if sd != nil {
			options |= windows.FILE_WRITE_THROUGH
		}
	}
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access, &oa, &status, nil, 0, share, disposition, options, 0, 0)
	if err != nil {
		return nil, ntError(err)
	}
	id, err := identify(h, kind)
	if err != nil || id.File.VolumeSerialNumber != parent.id.File.VolumeSerialNumber {
		windows.CloseHandle(h)
		return nil, errors.Join(ErrUntrusted, err)
	}
	return &object{h: h, id: id}, nil
}

func filepathLeaf(name string) bool {
	return filepath.IsLocal(name) && !strings.ContainsAny(name, "\\/:") &&
		!strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

// A registered root, directory or coordination object must always match
// its recorded FileID. Content-addressed files and CURRENT have separate
// integrity checks, and are never used to derive a lock identity.
func machineChild(parent *object, name string, kind ObjectKind, access uint32, create bool, expected *ObjectIdentity) (*object, error) {
	var sd *windows.SECURITY_DESCRIPTOR
	if create {
		var err error
		sd, err = creationDescriptor(kind)
		if err != nil {
			return nil, err
		}
	} else if expected == nil && kind != File {
		return nil, ErrUntrusted
	}
	child, err := ntChild(parent, name, kind, access, sharePinned, sd)
	if err != nil {
		return nil, err
	}
	if err := verifyACL(child.h, kind); err != nil || expected != nil && *expected != child.id {
		child.Close()
		return nil, errors.Join(ErrUntrusted, err)
	}
	return child, nil
}

type pins []*object

func (p pins) last() *object { return p[len(p)-1] }

func (p pins) close() error {
	var err error
	for i := len(p) - 1; i >= 0; i-- {
		err = errors.Join(err, p[i].Close())
	}
	return err
}

// Start at a local fixed NTFS volume. Neither UNC/device namespace paths
// nor a reparse point, even in an intermediate component, are admissible.
func pinLocal(path string) (pins, error) {
	if len(path) < 3 || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		len(filepath.VolumeName(path)) != 2 || path[1:3] != ":\\" {
		return nil, fs.ErrInvalid
	}
	root, err := windows.UTF16PtrFromString(path[:3])
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return nil, ErrUntrusted
	}
	h, err := windows.CreateFile(root, dirRead, sharePinned, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, fmt.Errorf("pin local volume: %w", err)
	}
	id, err := identify(h, Directory)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	p := pins{&object{h: h, id: id}}
	var flags uint32
	var system [32]uint16
	err = windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, &system[0], uint32(len(system)))
	if err != nil || flags&windows.FILE_PERSISTENT_ACLS == 0 || windows.UTF16ToString(system[:]) != "NTFS" {
		p.close()
		return nil, errors.Join(ErrUntrusted, err)
	}
	if len(path) == 3 {
		return p, nil
	}
	return pinComponents(p, strings.Split(path[3:], "\\"))
}

func pinComponents(p pins, parts []string) (pins, error) {
	for _, part := range parts {
		dir, err := ntChild(p.last(), part, Directory, dirRead, sharePinned, nil)
		if err != nil {
			p.close()
			return nil, fmt.Errorf("pin local component: %w", err)
		}
		p = append(p, dir)
	}
	return p, nil
}

func pinTrusted(path string) (pins, error) {
	p, err := pinLocal(path)
	if err != nil {
		return nil, err
	}
	for _, dir := range p[1:] {
		if err := verifyParentOwner(dir.h); err != nil {
			p.close()
			return nil, err
		}
	}
	return p, nil
}
