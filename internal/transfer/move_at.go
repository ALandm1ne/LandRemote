//go:build linux || darwin

package transfer

import "path/filepath"

func (j *JailRoot) moveExclusive(from, to string) error {
	src, err := j.fs.Open(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := j.fs.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer dst.Close()
	return renameExclusive(int(src.Fd()), filepath.Base(from), int(dst.Fd()), filepath.Base(to))
}
