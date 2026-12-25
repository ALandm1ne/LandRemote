//go:build !windows && !linux && !darwin

package transfer

// Root.Rename refuses existing directory targets. For files on platforms
// without an exclusive rename, first publish via an exclusive hard link.
func (j *JailRoot) moveExclusive(from, to string) error {
	info, err := j.fs.Lstat(from)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return j.fs.Rename(from, to)
	}
	if err := j.fs.Link(from, to); err != nil {
		return err
	}
	return j.fs.Remove(from)
}
