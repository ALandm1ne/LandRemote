package prefs

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// The application serializes writers. Pin the trusted state directory for
// this operation, then verify both the entry and its contents after syncing.
type storeSnapshot struct {
	dir      *os.Root
	name     string
	original fileImage
}

type fileImage struct {
	info os.FileInfo // nil if absent
	data []byte
}

var errStoreChanged = errors.New("prefs: unsafe or changed preference path")

func (s *Store) openSnapshot(create bool) (*storeSnapshot, error) {
	if s.path == "" {
		return nil, errors.New("prefs: empty path")
	}
	dir := filepath.Dir(s.path)
	// Inspect the supplied state directory (or the first existing parent
	// when creating it) before OpenRoot or MkdirAll could follow a link.
	for d := dir; ; d = filepath.Dir(d) {
		info, err := os.Lstat(d)
		if err == nil {
			if !info.IsDir() || isLink(info) {
				return nil, errStoreChanged
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) || !create || d == filepath.Dir(d) {
			return nil, err
		}
	}
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	snap := &storeSnapshot{dir: root, name: filepath.Base(s.path)}
	if err = snap.checkDir(); err == nil {
		snap.original, err = readImage(root, snap.name)
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return snap, nil
}

func (s *storeSnapshot) checkDir() error {
	named, err := os.Lstat(s.dir.Name())
	if err != nil || !named.IsDir() || isLink(named) {
		return errStoreChanged
	}
	pinned, err := s.dir.Stat(".")
	if err != nil || !os.SameFile(named, pinned) {
		return errStoreChanged
	}
	return nil
}

func readImage(dir *os.Root, name string) (fileImage, error) {
	named, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return fileImage{}, nil
	}
	if err != nil {
		return fileImage{}, err
	}
	if !named.Mode().IsRegular() || isLink(named) {
		return fileImage{}, errStoreChanged
	}
	f, err := dir.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return fileImage{}, errStoreChanged
	}
	if err != nil {
		return fileImage{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(named, info) || !singleLink(f, info) {
		return fileImage{}, errStoreChanged
	}
	data, err := io.ReadAll(f)
	if err == nil && int64(len(data)) != info.Size() {
		return fileImage{}, errStoreChanged
	}
	return fileImage{info, data}, err
}

func (before fileImage) check(dir *os.Root, name string) error {
	now, err := readImage(dir, name)
	if err != nil {
		return err
	}
	if (before.info == nil) != (now.info == nil) ||
		before.info != nil && (!os.SameFile(before.info, now.info) || !bytes.Equal(before.data, now.data)) {
		return errStoreChanged
	}
	return nil
}

// Stage in the pinned directory. Close before renaming on platforms with
// mandatory file sharing. The file ID comes from the handle we wrote.
func (s *storeSnapshot) stage(marker string, data []byte) (string, error) {
	name := s.name + marker + rand.Text()
	f, err := s.dir.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	staged := fileImage{info, data}
	if err == nil {
		err = staged.check(s.dir, name)
	}
	if err != nil {
		s.dir.Remove(name)
		return "", err
	}
	return name, nil
}

func (s *storeSnapshot) publish(c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	name, err := s.stage(".tmp-", append(data, '\n'))
	if err != nil {
		return err
	}
	defer s.dir.Remove(name)
	if err := s.checkDir(); err != nil {
		return err
	}
	if err := s.original.check(s.dir, s.name); err != nil {
		return err
	}
	return s.dir.Rename(name, s.name)
}
