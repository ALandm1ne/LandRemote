package devicegroup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPrivateFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "group-state.json")
	if _, err := readPrivate(path, 1); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing file", err)
	}
	for _, data := range []string{"first", "next"} {
		if err := writePrivate(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		got, err := readPrivate(path, int64(len(data)))
		if err != nil || string(got) != data {
			t.Fatal("private file did not round trip", err)
		}
		if _, err := readPrivate(path, int64(len(data)-1)); err == nil {
			t.Fatal("accepted oversized file")
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary file left behind", err)
	}
	if _, err := readPrivate(dir, 10); err == nil || writePrivate(dir, nil) == nil {
		t.Fatal("accepted a directory")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readPrivate(path, 10); !errors.Is(err, os.ErrPermission) {
		t.Fatal("accepted non-private file", err)
	}
}

func TestPrivateFilesRejectSymlinks(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "file"), filepath.Join(dir, "link")
	if err := writePrivate(path, []byte("private")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Skip(err)
	}
	if _, err := readPrivate(link, 10); err == nil || writePrivate(link, nil) == nil {
		t.Fatal("accepted symlink")
	}
}
