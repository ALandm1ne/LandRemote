package devicegroup

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Callers serialize access within a trusted state directory. Create the
// temporary file privately before writing any key material.
func writePrivate(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return os.ErrPermission
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), ".group-"+rand.Text())
	f, err := createPrivate(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err := privateInfo(f); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readPrivate(path string, limit int64) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := privateInfo(f)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, info) {
		return nil, os.ErrPermission
	}
	if info.Size() > limit {
		return nil, errors.New("devicegroup: local file exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err == nil && int64(len(data)) != info.Size() {
		return nil, errors.New("devicegroup: local file changed during read")
	}
	return data, err
}

func privateInfo(f *os.File) (os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	return info, checkPrivate(f, info)
}
