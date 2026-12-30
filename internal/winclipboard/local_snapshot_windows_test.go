package winclipboard

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"landremote/internal/clipboardwire"
)

func TestLocalFileSnapshotReaders(t *testing.T) {
	path, id := localFileFixture(t)
	data := bytes.Repeat([]byte("abc"), clipboardwire.MaxFileRangeBytes/2)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	open := func() LocalFileSnapshot {
		s, err := NewLocalFileSnapshot(t.Context(), id, []string{path}, func() bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s, other := open(), open()
	s.Offer().Entries[0].Size = 0
	r, err := s.OpenReader(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	buf := make([]byte, len(data))
	n, err := r.Read(buf)
	if n != clipboardwire.MaxFileRangeBytes || err != nil {
		t.Fatal(n, err)
	}
	if _, err = io.ReadFull(r, buf[n:]); err != nil || !bytes.Equal(buf, data) {
		t.Fatal("short or invalid contents", err)
	}
	if _, err = r.Read(buf); err != io.EOF {
		t.Fatal(err)
	}
	if err := s.Revalidate(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err = r.Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = s.OpenReader(t.Context(), 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := other.Revalidate(t.Context()); err != nil {
		t.Fatal("shared cancellation", err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := other.Revalidate(t.Context()); !errors.Is(err, clipboardwire.ErrFileStale) {
		t.Fatal(err)
	}
}

func TestLocalFileSnapshotDirectoryAndEmptyFile(t *testing.T) {
	path, id := localFileFixture(t)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	s, err := NewLocalFileSnapshot(t.Context(), id, []string{filepath.Dir(path)}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, index := range []uint32{0, 2, ^uint32(0)} {
		if _, err := s.OpenReader(t.Context(), index); !errors.Is(err, ErrUnsupported) {
			t.Fatal(index, err)
		}
	}
	r, err := s.OpenReader(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, clipboardwire.ErrFileStale) {
		t.Fatal(err)
	}
	r.Close()
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
