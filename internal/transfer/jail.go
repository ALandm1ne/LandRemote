package transfer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// JailRoot pins a locally selected directory. All filesystem operations on
// peer-supplied names use os.Root, including after the lexical and link checks.
type JailRoot struct {
	fs *os.Root
}

func NewJailRoot(root string) (*JailRoot, error) {
	if root == "" {
		return nil, ErrPathOutsideRoot
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	if unsafeLink(info) {
		return nil, ErrPathOutsideRoot
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	fs, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	pinned, err := fs.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		fs.Close()
		return nil, ErrPathOutsideRoot
	}
	return &JailRoot{fs}, nil
}

func (j *JailRoot) Close() error { return j.fs.Close() }

// Keep partial files, sidecars and atomic-write temporaries private to the store.
func isReservedName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), ".landremote-")
}

// Parse both path separators on every OS. Check each component before Clean
// so that a later ".." can never erase an unsafe earlier component.
func cleanRelative(path string, allowRoot bool) (string, error) {
	if len(path) > 4096 {
		return "", ErrLimitExceeded
	}
	path = strings.ReplaceAll(path, "\\", "/")
	if strings.HasPrefix(path, "/") || len(path) >= 2 && path[1] == ':' {
		return "", ErrPathOutsideRoot
	}
	depth := 0
	for part := range strings.SplitSeq(path, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", ErrPathOutsideRoot
		}
		if ValidateFileName(part) != nil || isReservedName(part) {
			return "", ErrInvalidName
		}
		depth++
		if depth > 64 {
			return "", ErrLimitExceeded
		}
	}
	rel := filepath.Clean(filepath.FromSlash(path))
	if !filepath.IsLocal(rel) || rel == "." && !allowRoot {
		return "", ErrPathOutsideRoot
	}
	return rel, nil
}

func (j *JailRoot) exists(rel string) (bool, error) {
	info, err := j.fs.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if unsafeLink(info) {
		return false, ErrPathOutsideRoot
	}
	return true, nil
}

func (j *JailRoot) resolve(path string, allowRoot bool) (string, error) {
	rel, err := cleanRelative(path, allowRoot)
	if err != nil {
		return "", err
	}
	deepest := "."
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		next := filepath.Join(deepest, name)
		exists, err := j.exists(next)
		if err != nil {
			return "", err
		}
		if !exists {
			break
		}
		deepest = next
	}
	// Check the deepest existing ancestor even for creation requests. Recheck
	// its components to catch aliases such as Windows short names.
	real, err := filepath.EvalSymlinks(filepath.Join(j.fs.Name(), deepest))
	if err != nil {
		return "", err
	}
	ancestor, err := filepath.Rel(j.fs.Name(), real)
	if err != nil || !filepath.IsLocal(ancestor) {
		return "", ErrPathOutsideRoot
	}
	if _, err := cleanRelative(ancestor, true); err != nil {
		return "", err
	}
	return rel, nil
}

// A check followed by an ordinary rename would overwrite a concurrent
// creator. Use the platform's exclusive operation unless replacement was
// explicitly authorized.
func (j *JailRoot) move(from, to string, overwrite bool) error {
	info, err := j.fs.Lstat(from)
	if err != nil {
		return err
	}
	if unsafeLink(info) || (!info.IsDir() && !info.Mode().IsRegular()) {
		return ErrPathOutsideRoot
	}
	if overwrite && !info.IsDir() {
		return j.fs.Rename(from, to)
	}
	return j.moveExclusive(from, to)
}
