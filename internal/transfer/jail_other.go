//go:build !windows && !unix

package transfer

import "os"

func unsafeLink(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }

// No portable link count on these targets. Never reopen a partial for writing.
func singleLink(*os.File, os.FileInfo) bool { return false }
