package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func defaultCacheRoot() (string, error) {
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || !validCachePath(local) {
		return "", errUnsafeCache
	}
	return filepath.Join(local, "LandRemote", "updates"), nil
}

func validCachePath(path string) bool {
	if len(path) <= 3 || path[1:3] != `:\` || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		!(path[0] >= 'A' && path[0] <= 'Z' || path[0] >= 'a' && path[0] <= 'z') {
		return false
	}
	for name := range strings.SplitSeq(path[3:], `\`) {
		if !filepath.IsLocal(name) || strings.ContainsAny(name, `/:"*?<>|`) || strings.TrimRight(name, ". ") != name {
			return false
		}
	}
	return true
}

func checkCacheVolume(path string) error {
	if !validCachePath(path) {
		return errUnsafeCache
	}
	drive, err := windows.UTF16PtrFromString(path[:3])
	var fs [64]uint16
	var flags uint32
	if err != nil || windows.GetDriveType(drive) != windows.DRIVE_FIXED ||
		windows.GetVolumeInformation(drive, nil, 0, nil, nil, &flags, &fs[0], uint32(len(fs))) != nil ||
		flags&windows.FILE_PERSISTENT_ACLS == 0 || windows.UTF16ToString(fs[:]) != "NTFS" {
		return errUnsafeCache
	}
	return nil
}

func cacheFreeSpace(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(p, &available, nil, nil)
	return available, err
}

func cacheObjectID(f *os.File, directory bool) (cacheIdentity, error) {
	var info windows.ByHandleFileInformation
	h := windows.Handle(f.Fd())
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_DISK || windows.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		!directory && info.NumberOfLinks != 1 {
		return cacheIdentity{}, errUnsafeCache
	}
	return cacheIdentity{uint64(info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, nil
}

// Access is checked by CreateFile with the caller's token. In addition, refuse
// existing objects owned by, or granting mutations to, an unrelated principal.
// Never "repair" the DACL on an existing object.
func privateCacheObject(h windows.Handle) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	trusted := func(sid *windows.SID) bool {
		return sid != nil && (sid.Equals(user.User.Sid) || sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || !trusted(owner) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	const mutations = windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.WRITE_DAC | windows.WRITE_OWNER |
		windows.DELETE | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES |
		windows.FILE_WRITE_EA | 0x40 // FILE_DELETE_CHILD
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Mask&mutations != 0 && !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return false
		}
	}
	return true
}

func cacheHandle(path string, access, share, disposition uint32, directory, private bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, errUnsafeCache
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if directory {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	if private {
		access |= windows.READ_CONTROL
	}
	h, err := windows.CreateFile(name, access|windows.FILE_READ_ATTRIBUTES, share, nil, disposition, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	if _, err := cacheObjectID(f, directory); err != nil || private && !privateCacheObject(h) {
		f.Close()
		return nil, errUnsafeCache
	}
	return f, nil
}

func cacheDirectory(path string, private bool) (*os.File, error) {
	var access uint32
	if private {
		// On a directory these are FILE_ADD_FILE and FILE_ADD_SUBDIRECTORY.
		access = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_LIST_DIRECTORY
	}
	return cacheHandle(path, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, true, private)
}

func cacheFile(path string, mode int) (*os.File, error) {
	access := uint32(windows.GENERIC_READ)
	disposition := uint32(windows.OPEN_EXISTING)
	if mode&os.O_CREATE != 0 {
		disposition = windows.OPEN_ALWAYS
		if mode&os.O_EXCL != 0 {
			disposition = windows.CREATE_NEW
		}
	}
	if mode&os.O_APPEND != 0 {
		access = windows.FILE_APPEND_DATA
	} else if mode&(os.O_WRONLY|os.O_RDWR) != 0 {
		access |= windows.GENERIC_WRITE
	}
	return cacheHandle(path, access, windows.FILE_SHARE_READ, disposition, false, true)
}

func openCacheLock(path string, create bool) (*os.File, error) {
	// LockFileEx accepts GENERIC_READ for both shared and exclusive locks.
	// No participant can rewrite, truncate or replace the lock file.
	mode := os.O_RDONLY
	if create {
		mode |= os.O_CREATE
	}
	return cacheFile(path, mode)
}

func tryCacheByte(f *os.File, offset uint64, exclusive bool) (func(), error) {
	h := windows.Handle(f.Fd())
	ov := windows.Overlapped{Offset: uint32(offset), OffsetHigh: uint32(offset >> 32)}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if err := windows.LockFileEx(h, flags, 0, 1, 0, &ov); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errControlBusy
		}
		return nil, err
	}
	return func() { windows.UnlockFileEx(h, 0, 1, 0, &ov) }, nil
}

func cacheRenameExclusive(from, to string, id cacheIdentity, directory bool) error {
	dir, err := cacheHandle(from, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, directory, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if got, err := cacheObjectID(dir, directory); err != nil || got != id {
		return errUnsafeCache
	}
	name, err := windows.UTF16FromString(to)
	if err != nil || len(name) > 32767 {
		return errUnsafeCache
	}
	// FILE_RENAME_INFO, with ReplaceIfExists=false. Both parents remain
	// pinned on the same volume for the entire rename and final reopen.
	var info struct {
		replace uint32
		root    windows.Handle
		length  uint32
		name    [32767]uint16
	}
	info.length = uint32(2 * copy(info.name[:], name[:len(name)-1]))
	return windows.SetFileInformationByHandle(windows.Handle(dir.Fd()), windows.FileRenameInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Offsetof(info.name))+info.length)
}

func removeCacheObject(path string, id cacheIdentity, directory bool) error {
	f, err := cacheHandle(path, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, directory, true)
	if err != nil {
		return err
	}
	defer f.Close()
	if got, err := cacheObjectID(f, directory); err != nil || got != id {
		return errUnsafeCache
	}
	dispose := byte(1)
	return windows.SetFileInformationByHandle(windows.Handle(f.Fd()), windows.FileDispositionInfo, &dispose, 1)
}

func protectApproval(raw []byte, decrypt bool) ([]byte, error) {
	// The shared helper invokes user-scoped CryptProtectData/UnprotectData
	// with CRYPTPROTECT_UI_FORBIDDEN and clears the native output buffer.
	return protectSignalSecret(raw, decrypt)
}
