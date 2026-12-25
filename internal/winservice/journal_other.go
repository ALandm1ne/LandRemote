//go:build !windows

package winservice

import "os"

func replaceJournalFile(src, dst string) error {
	return os.Rename(src, dst)
}
