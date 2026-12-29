//go:build unix

package transfer

import (
	"os"

	"golang.org/x/sys/unix"
)

func unsafeLink(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }

func singleLink(f *os.File, _ os.FileInfo) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Nlink == 1
}
