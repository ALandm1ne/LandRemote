package main

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func updateConfigPath(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	shared := os.Getenv("ProgramData")
	if shared == "" {
		shared = `C:\ProgramData`
	}
	if inProgramData(shared, dir) {
		local := os.Getenv("LOCALAPPDATA")
		if !filepath.IsAbs(local) || inProgramData(shared, local) {
			return "", errUpdateConfig
		}
		dir = filepath.Join(local, "LandRemote")
	}
	return filepath.Join(dir, updateConfigName), nil
}

// Expand only potential short components. A missing suffix stays literal.
// GetLongPathName may fail when a higher ancestor denies enumeration, even
// though we can look up the exact child. Never expand wildcard patterns.
func longComparisonPath(path string) string {
	if !strings.Contains(path, "~") {
		return path
	}
	volume := filepath.VolumeName(path)
	prefix := volume
	tail := path[len(volume):]
	if strings.HasPrefix(tail, `\`) {
		prefix += `\`
	}
	for _, part := range strings.Split(tail, `\`) {
		prefix = filepath.Join(prefix, part)
		if !strings.Contains(part, "~") || strings.ContainsAny(part, "*?") {
			continue
		}
		ptr, err := windows.UTF16PtrFromString(prefix)
		if err != nil {
			continue
		}
		buf := make([]uint16, windows.MAX_PATH)
		n, err := windows.GetLongPathName(ptr, &buf[0], uint32(len(buf)))
		if err == nil && n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			n, err = windows.GetLongPathName(ptr, &buf[0], uint32(len(buf)))
		}
		if err == nil && n > 0 && n < uint32(len(buf)) {
			prefix = windows.UTF16ToString(buf[:n])
		} else if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			var data windows.Win32finddata
			if h, err := windows.FindFirstFile(ptr, &data); err == nil {
				windows.FindClose(h)
				prefix = filepath.Join(filepath.Dir(prefix), windows.UTF16ToString(data.FileName[:]))
			}
		}
	}
	return prefix
}

// Normalize only for comparisons. Keep extended paths intact for file I/O.
func comparisonPath(path string) string {
	path = longComparisonPath(filepath.Clean(path))
	const unc = `\\?\UNC\`
	if len(path) >= len(unc) && strings.EqualFold(path[:len(unc)], unc) {
		return `\\` + path[len(unc):]
	}
	return strings.TrimPrefix(path, `\\?\`)
}

func inProgramData(root, dir string) bool {
	// filepath.Rel compares Windows volumes and components case-insensitively.
	rel, err := filepath.Rel(comparisonPath(root), comparisonPath(dir))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Windows ignores POSIX permission bits. Create a new per-user directory
// with inheritable user/SYSTEM access, leaving existing state ACLs alone.
func prepareUpdateDir(dir string) error {
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	err := createPrivateUpdateDir(dir)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil
	}
	return err
}

func createPrivateUpdateDir(dir string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	return windows.CreateDirectory(name, &sa)
}

func protectUpdateToken(token string) (string, error) {
	if token == "" {
		return "", errUpdateConfig
	}
	data := []byte(token)
	defer clear(data)
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", errUpdateConfig
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return base64.StdEncoding.EncodeToString(unsafe.Slice(out.Data, out.Size)), nil
}

func unprotectUpdateToken(encoded string) (string, error) {
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return "", errUpdateConfig
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out) != nil {
		return "", errUpdateConfig
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	plain := unsafe.Slice(out.Data, out.Size)
	defer clear(plain)
	if len(plain) == 0 {
		return "", errUpdateConfig
	}
	return string(plain), nil
}
