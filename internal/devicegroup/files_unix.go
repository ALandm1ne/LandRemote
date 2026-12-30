//go:build unix

package devicegroup

import (
	"os"
	"syscall"
)

func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

func checkPrivate(_ *os.File, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode() != 0600 {
		return os.ErrPermission
	}
	return nil
}
