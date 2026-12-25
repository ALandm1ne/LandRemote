//go:build !windows

package windisplay

import "os"

func replaceJournalFile(src, dst string) error { return os.Rename(src, dst) }
