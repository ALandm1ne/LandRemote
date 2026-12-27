package winupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/releasesig"
)

// Set the owner as well as the DACL. A filtered token for the initiating
// administrator must not have the owner's implicit right to rewrite the DACL.
const stageSecurity = "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)"

type stagedInstaller struct {
	path string
	file *os.File
	dir  string
	pins stagePins
}

func stageInstaller(req TransactionRequest, opID string) (*stagedInstaller, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return nil, err
	}
	return stageInstallerAt(req, opID, root, stageSecurity)
}

func stageInstallerAt(req TransactionRequest, opID, root, security string) (_ *stagedInstaller, err error) {
	// Create a fresh leaf directly under ProgramData. Never reuse an existing
	// LandRemote directory, even if it appears to have the expected permissions.
	dir := "LandRemote-update-" + opID
	name := "LandRemote-Setup-" + strings.TrimPrefix(req.TargetVersion, "v") + "-x64.exe"
	var release releasesig.B2Release
	if req.B2Evidence != nil || req.Managed != nil {
		release, err = req.B2Evidence.verify(req.TargetVersion)
		if err != nil {
			return nil, err
		}
		if release.SHA256 != req.ExpectedSHA256 || filepath.Base(req.InstallerPath) != release.Installer {
			return nil, errors.New("B2 evidence does not authorize this installer")
		}
		name = release.Installer
	}
	sd, err := windows.SecurityDescriptorFromString(security)
	if err != nil {
		return nil, err
	}
	src, err := stageOpenSource(req.InstallerPath)
	if err != nil {
		return nil, fmt.Errorf("open installer: %w", err)
	}
	defer src.Close()
	pins, err := stagePinDirectory(root)
	if err != nil {
		return nil, fmt.Errorf("open staging root: %w", err)
	}
	s := &stagedInstaller{pins: pins}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.close())
		}
	}()
	h, err := stageOpen(pins.last(), dir, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, sd)
	if err != nil {
		return nil, fmt.Errorf("create protected staging directory: %w", err)
	}
	s.pins = append(s.pins, h)
	s.dir = filepath.Join(root, dir)
	dst, err := stageOpen(h, name, windows.FILE_NON_DIRECTORY_FILE, windows.FILE_GENERIC_WRITE, sd)
	if err != nil {
		return nil, fmt.Errorf("create staged installer: %w", err)
	}
	s.path = filepath.Join(s.dir, name)
	out := os.NewFile(uintptr(dst), s.path)
	// Bound the elevated copy to the same limit as the application downloader.
	const maxInstaller = 2 << 30
	n, copyErr := io.Copy(out, io.LimitReader(src, maxInstaller+1))
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return nil, fmt.Errorf("copy staged installer: %w", err)
	}
	if n == 0 || n > maxInstaller {
		return nil, errors.New("invalid staged installer size")
	}

	// Reopen and hash the actual staged file. Hold FILE_SHARE_READ only from
	// here until Setup has exited, including throughout the session drain.
	locked, err := stageOpen(h, name, windows.FILE_NON_DIRECTORY_FILE, windows.FILE_GENERIC_READ, nil)
	if err != nil {
		return nil, fmt.Errorf("lock staged installer: %w", err)
	}
	s.file = os.NewFile(uintptr(locked), s.path)
	if req.B2Evidence != nil {
		if err := verifyB2Handle(s.file, release); err != nil {
			return nil, err
		}
		return s, nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, s.file); err != nil {
		return nil, fmt.Errorf("hash staged installer: %w", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != req.ExpectedSHA256 {
		return nil, errors.New("staged installer SHA-256 mismatch")
	}
	return s, nil
}

// Only remove objects this invocation successfully created. Never recurse
// through a path supplied by another process.
func (s *stagedInstaller) close() error {
	var err error
	if s.file != nil {
		err = s.file.Close()
		s.file = nil
	}
	if s.path != "" {
		err = errors.Join(err, os.Remove(s.path))
		s.path = ""
	}
	if s.dir != "" {
		err = errors.Join(err, windows.CloseHandle(s.pins.last()))
		s.pins = s.pins[:len(s.pins)-1]
		err = errors.Join(err, os.Remove(s.dir))
		s.dir = ""
	}
	s.pins.close()
	s.pins = nil
	return err
}

func stageOpenSource(path string) (*os.File, error) {
	if filepath.Clean(path) != path {
		return nil, windows.ERROR_INVALID_NAME
	}
	pins, err := stagePinDirectory(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer pins.close()
	h, err := stageOpen(pins.last(), filepath.Base(path), windows.FILE_NON_DIRECTORY_FILE, windows.FILE_GENERIC_READ, nil)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

type stagePins []windows.Handle

func (p stagePins) last() windows.Handle { return p[len(p)-1] }

func (p stagePins) close() {
	for i := len(p) - 1; i >= 0; i-- {
		windows.CloseHandle(p[i])
	}
}

// OpenDirectoryPin adds one no-delete, no-reparse, attribute-only pin.
// The caller keeps the parent chain alive through the entire operation.
func OpenDirectoryPin(parent *os.File, name string) (*os.File, error) {
	var root windows.Handle
	path := name
	if parent == nil {
		if len(name) != 3 || name[1:] != `:\` || !filepath.IsAbs(name) {
			return nil, windows.ERROR_INVALID_NAME
		}
		p, err := windows.UTF16PtrFromString(name)
		if err != nil || windows.GetDriveType(p) != windows.DRIVE_FIXED {
			return nil, windows.ERROR_INVALID_DRIVE
		}
		name = `\??\` + name
	} else {
		root = windows.Handle(parent.Fd())
		if root == 0 || root == windows.InvalidHandle {
			return nil, windows.ERROR_INVALID_HANDLE
		}
		path = filepath.Join(parent.Name(), name)
	}
	h, err := stageOpen(root, name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, nil)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// Walk from a local volume root, pinning every opened directory against
// rename. A path check followed by an absolute open would allow junction swaps.
func stagePinDirectory(path string) (stagePins, error) {
	if len(path) < 3 || path[1:3] != `:\` || filepath.Clean(path) != path {
		return nil, windows.ERROR_INVALID_NAME
	}
	root, err := windows.UTF16PtrFromString(path[:3])
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return nil, errors.New("update requires a local fixed drive")
	}
	names := []string{`\??\` + path[:3]}
	if path[3:] != "" {
		names = append(names, strings.Split(path[3:], `\`)...)
	}
	var pins stagePins
	var parent windows.Handle
	for i, name := range names {
		h, err := stageOpen(parent, name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, nil)
		if err != nil {
			pins.close()
			return nil, fmt.Errorf("pin update directory component %d: %w", i, err)
		}
		pins = append(pins, h)
		parent = h
	}
	return pins, nil
}

// A non-nil descriptor always means create new. Never apply a new ACL to
// somebody else's file or accept a volume that silently ignores the ACL.
func stageOpen(parent windows.Handle, name string, kind, access uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	if parent != 0 && (!filepath.IsLocal(name) || strings.ContainsAny(name, `\/:`) || strings.TrimRight(name, ". ") != name) {
		return 0, windows.ERROR_INVALID_NAME
	}
	if sd != nil && kind == windows.FILE_DIRECTORY_FILE {
		var flags uint32
		if err := windows.GetVolumeInformationByHandle(parent, nil, 0, nil, nil, &flags, nil, 0); err != nil {
			return 0, err
		}
		if flags&windows.FILE_PERSISTENT_ACLS == 0 {
			return 0, errors.New("update volume does not support persistent ACLs")
		}
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	a := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE, SecurityDescriptor: sd}
	a.Length = uint32(unsafe.Sizeof(a))
	if parent != 0 {
		a.Attributes |= windows.OBJ_DONT_REPARSE
	}
	share := uint32(windows.FILE_SHARE_READ)
	if kind == windows.FILE_DIRECTORY_FILE {
		share |= windows.FILE_SHARE_WRITE
	}
	disposition := uint32(windows.FILE_OPEN)
	if sd != nil {
		disposition = windows.FILE_CREATE
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	options := kind | windows.FILE_OPEN_REPARSE_POINT
	// Parent pins only require attribute queries. No I/O wait is issued on
	// a directory handle, and an ancestor may deny SYNCHRONIZE.
	if kind != windows.FILE_DIRECTORY_FILE || sd != nil {
		access |= windows.SYNCHRONIZE
		options |= windows.FILE_SYNCHRONOUS_IO_NONALERT
	}
	err = windows.NtCreateFile(&h, access, &a, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL,
		share, disposition, options, 0, 0)
	if err != nil {
		return 0, err
	}
	if sd == nil {
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			windows.CloseHandle(h)
			return 0, errors.Join(err, errors.New("unsafe update path or reparse point"))
		}
	}
	return h, nil
}
