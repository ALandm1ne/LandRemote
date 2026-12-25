//go:build unix

package transfer

import (
	"os"
	"syscall"
)

func unsafeLink(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }

func singleLink(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
