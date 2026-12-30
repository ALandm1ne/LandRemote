//go:build windows

package winclipboard

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"

	"landremote/internal/clipboardwire"
)

func TestFormatSelectionBeforeFetch(t *testing.T) {
	const pngID = 0xc123
	for _, tc := range []struct {
		allowed   clipboardwire.Kind
		available []uintptr
		want      uintptr
	}{
		{clipboardwire.KindText, []uintptr{cfDrop, cfText}, 0},
		{clipboardwire.KindImagePNG, []uintptr{cfDrop, pngID}, 0},
		{clipboardwire.KindFileList, []uintptr{cfText, pngID, cfDIB}, 0},
		// Automatic file copies require both clipboard and file grants.
		{clipboardwire.KindFileList, []uintptr{cfText, pngID, cfDrop}, 0},
		{clipboardwire.KindText, []uintptr{pngID, cfText}, cfText},
		{clipboardwire.KindImagePNG, []uintptr{pngID, cfDIB, cfText}, pngID},
		{clipboardwire.KindImagePNG, []uintptr{cfDIB, cfText}, cfDIB},
	} {
		n := native{png: pngID, w: &Watcher{opts: Options{AllowedKind: func(k clipboardwire.Kind) bool { return k == tc.allowed }}}}
		if got := n.selectFormat(func(id uintptr) bool { return slices.Contains(tc.available, id) }); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	n := native{png: pngID, w: &Watcher{opts: Options{AllowedKind: func(k clipboardwire.Kind) bool { return k == clipboardwire.KindFileList || k == clipboardwire.KindText }}}}
	if got := n.selectFormat(func(uintptr) bool { return true }); got != cfDrop {
		t.Fatal("dual grant denied HDROP", got)
	}
}

// Inspect just the byte representations. Never open the Windows clipboard.
func TestNativeClipboardFormats(t *testing.T) {
	const pngFormat = 0xc123
	c := Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "A📎"}}
	f, e := formats(c, pngFormat)
	if e != nil || len(f) != 1 || f[0].format != cfText || !bytes.Equal(f[0].data, []byte{65, 0, 0x3d, 0xd8, 0xce, 0xdc, 0, 0}) {
		t.Fatal(f, e)
	}
	var b bytes.Buffer
	if e := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 2, 3))); e != nil {
		t.Fatal(e)
	}
	c.Item = clipboardwire.Item{Kind: clipboardwire.KindImagePNG, ImagePNG: b.Bytes()}
	padded := append(bytes.Clone(b.Bytes()), 1, 2, 3, 4)
	actual, err := registeredPNG(padded)
	if err != nil || !bytes.Equal(actual, b.Bytes()) {
		t.Fatal("PNG allocation padding escaped", err)
	}
	f, e = formats(c, pngFormat)
	if e != nil || len(f) != 2 || f[0].format != pngFormat || !bytes.Equal(f[0].data, b.Bytes()) || f[1].format != cfDIB {
		t.Fatal(e)
	}
	if _, e := DIBToPNG(f[1].data); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(t.TempDir(), "staged (1).txt")
	if e := os.WriteFile(path, []byte("ok"), 0600); e != nil {
		t.Fatal(e)
	}
	c = Content{Item: clipboardwire.Item{Kind: clipboardwire.KindFileList, Files: []clipboardwire.FileEntry{{Name: "staged.txt", Size: 2}}}}
	if _, e := formats(c, pngFormat); e == nil {
		t.Fatal("published unstaged files")
	}
	c.LocalPaths = []string{path}
	f, e = formats(c, pngFormat)
	if e != nil || len(f) != 1 || f[0].format != cfDrop {
		t.Fatal(e)
	}
	d := f[0].data
	if len(d) < 24 || le.Uint32(d) != 20 || le.Uint32(d[16:]) != 1 || !bytes.Equal(d[len(d)-4:], []byte{0, 0, 0, 0}) {
		t.Fatal("invalid DROPFILES")
	}
	var units []uint16
	for j := 20; j < len(d)-4; j += 2 {
		units = append(units, le.Uint16(d[j:]))
	}
	if got := string(utf16.Decode(units)); got != path {
		t.Fatal(got)
	}
	c.Item.Files[0].Size++
	if _, e := formats(c, pngFormat); e == nil {
		t.Fatal("accepted changed staging file")
	}
}
