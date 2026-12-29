//go:build darwin || linux

package peerstate

import (
	"errors"
	"os"
	"syscall"
)

var ErrStateUnavailable = errors.New("state unavailable")

// LockControllerDir locks the directory across helpers, including the interval awaiting SAS.
func LockControllerDir(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	if syscall.Fstat(fd, &stat) != nil || int(stat.Uid) != os.Geteuid() || stat.Mode&0077 != 0 || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		syscall.Close(fd)
		return nil, ErrStateUnavailable
	}
	return func() { syscall.Close(fd) }, nil
}
