package winclipboard

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"landremote/internal/clipboardwire"
)

func TestFileGroupDescriptorWLayout(t *testing.T) {
	entries := []clipboardwire.FileDescriptorEntry{
		{Name: "dir", Attributes: 0x10},
		{Name: "dir/中文📎", Attributes: 0x21, Size: 0x123456789, LastWriteTime: 0x01d9abcd98765432},
		{Name: "empty"},
	}
	// Literal SDK offsets and bytes, independent of both codecs. All unused
	// fields and the remainder of cFileName[MAX_PATH] must be zero on send.
	want := make([]byte, 4+3*592)
	want[0] = 3
	dir, file, empty := want[4:], want[596:], want[1188:]
	copy(dir, []byte{0x04, 0x40, 0, 0x80})
	dir[36] = 0x10
	copy(dir[72:], []byte{'d', 0, 'i', 0, 'r', 0})
	copy(file, []byte{0x64, 0x40, 0, 0x80})
	file[36] = 0x21
	copy(file[56:], []byte{0x32, 0x54, 0x76, 0x98, 0xcd, 0xab, 0xd9, 0x01})
	copy(file[64:], []byte{1, 0, 0, 0, 0x89, 0x67, 0x45, 0x23})
	copy(file[72:], []byte{'d', 0, 'i', 0, 'r', 0, '\\', 0, 0x2d, 0x4e, 0x87, 0x65, 0x3d, 0xd8, 0xce, 0xdc})
	copy(empty, []byte{0x40, 0x40, 0, 0x80})
	copy(empty[72:], []byte{'e', 0, 'm', 0, 'p', 0, 't', 0, 'y', 0})

	b, err := MarshalFileGroupDescriptorW(entries)
	if err != nil || !bytes.Equal(b, want) {
		t.Fatalf("unexpected FILEGROUPDESCRIPTORW layout (%d bytes), err %v", len(b), err)
	}
	got, err := UnmarshalFileGroupDescriptorW(want)
	if err != nil || !slices.Equal(got, entries) {
		t.Fatal(got, err)
	}
	entries[1].Fingerprint[0] = 1
	if b, err := MarshalFileGroupDescriptorW(entries); err != nil || !bytes.Equal(b, want) {
		t.Fatal("wire fingerprint affected native representation", err)
	}
	// The W format identifies the encoding even for older providers that
	// omit FD_UNICODE. Unflagged metadata has unspecified contents.
	empty[1] = 0 // Older providers may omit FD_PROGRESSUI too.
	empty[3], empty[36], empty[56] = 0, 0x10, 0x01
	got, err = UnmarshalFileGroupDescriptorW(want)
	if err != nil || got[2] != entries[2] {
		t.Fatal(got, err)
	}
}

func TestFileGroupDescriptorWLimits(t *testing.T) {
	entries := make([]clipboardwire.FileDescriptorEntry, clipboardwire.MaxFileEntries)
	entries[0] = clipboardwire.FileDescriptorEntry{Name: "dir", Attributes: 0x10}
	entries[1].Name = "dir/" + strings.Repeat("📎", 127) + "x" // 259 WCHARs
	for i := 2; i < len(entries); i++ {
		entries[i].Name = fmt.Sprintf("file%d", i)
	}
	b, err := MarshalFileGroupDescriptorW(entries)
	if err != nil || len(b) != 4+len(entries)*592 || !bytes.Equal(b[596+588:596+592], []byte{'x', 0, 0, 0}) {
		t.Fatal("maximum group", err)
	}
	got, err := UnmarshalFileGroupDescriptorW(b)
	if err != nil || !slices.Equal(got, entries) {
		t.Fatal("maximum group round trip", err)
	}
	if _, err := MarshalFileGroupDescriptorW(append(entries, clipboardwire.FileDescriptorEntry{Name: "extra"})); err == nil {
		t.Fatal("oversized group")
	}
	entries[1].Name += "x"
	if _, err := MarshalFileGroupDescriptorW(entries); err == nil {
		t.Fatal("missing space for NUL")
	}
}

func TestFileGroupDescriptorWMalformed(t *testing.T) {
	valid, err := MarshalFileGroupDescriptorW([]clipboardwire.FileDescriptorEntry{{Name: "a"}})
	if err != nil {
		t.Fatal(err)
	}
	reject := func(b []byte) {
		t.Helper()
		if got, err := UnmarshalFileGroupDescriptorW(b); err == nil || got != nil {
			t.Fatalf("accepted malformed group of %d bytes", len(b))
		}
	}
	for n := range len(valid) {
		reject(valid[:n])
	}
	reject(append(bytes.Clone(valid), 0))
	reject(make([]byte, 4))
	over := make([]byte, 4+592*(clipboardwire.MaxFileEntries+1))
	le.PutUint32(over, clipboardwire.MaxFileEntries+1)
	reject(over)
	for name, mutate := range map[string]func([]byte){
		"count overflow":      func(b []byte) { le.PutUint32(b, 0xffffffff) },
		"reserved flags":      func(b []byte) { b[4+2] = 0x01 },
		"invalid timestamp":   func(b []byte) { b[4], b[4+63] = 0x60, 0x80 },
		"reparse point":       func(b []byte) { b[4], b[4+37] = 0x44, 0x04 },
		"size overflow":       func(b []byte) { le.PutUint32(b[4+64:], 0x80000000) },
		"missing size":        func(b []byte) { b[4] = 0 },
		"directory with data": func(b []byte) { b[4], b[4+36], b[4+68] = 0x44, 0x10, 1 },
		"empty name":          func(b []byte) { b[4+72] = 0 },
		"high surrogate":      func(b []byte) { b[4+73] = 0xd8 },
		"low surrogate":       func(b []byte) { b[4+73] = 0xdc },
		"traversal":           func(b []byte) { copy(b[4+72:], []byte{'.', 0, '.', 0, '\\', 0, 'a', 0}) },
		"no terminator": func(b []byte) {
			for pos := 4 + 72; pos < len(b); pos += 2 {
				b[pos] = 'x'
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := bytes.Clone(valid)
			mutate(b)
			if got, err := UnmarshalFileGroupDescriptorW(b); err == nil || got != nil {
				t.Fatal("accepted malformed descriptor", got)
			}
		})
	}
}

func FuzzFileGroupDescriptorW(f *testing.F) {
	b, err := MarshalFileGroupDescriptorW([]clipboardwire.FileDescriptorEntry{
		{Name: "a", Size: 1<<32 + 5},
		{Name: "日📎", Attributes: 0x10},
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(b[:len(b)-1])
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := UnmarshalFileGroupDescriptorW(b)
		if err != nil {
			return
		}
		native, err := MarshalFileGroupDescriptorW(got)
		if err != nil || len(native) != len(b) {
			t.Fatal("cannot re-encode decoded file group", err)
		}
		again, err := UnmarshalFileGroupDescriptorW(native)
		if err != nil || !slices.Equal(got, again) {
			t.Fatal("unstable descriptor round trip", err)
		}
	})
}
