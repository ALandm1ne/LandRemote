package clipboardwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

func roundtrip(t *testing.T, i Item) [][]byte {
	t.Helper()
	b, e := EncodeItem(i)
	if e != nil {
		t.Fatal(e)
	}
	var r Reassembler
	var got *Item
	for j, frame := range b {
		if len(frame) > MaxWireMessageBytes || len(frame) >= 16384 {
			t.Fatal(len(frame))
		}
		got, e = r.Push(frame)
		if e != nil || (j == len(b)-1) != (got != nil) {
			t.Fatalf("frame %d: %v", j, e)
		}
	}
	i.SHA256, _ = Digest(i)
	if !reflect.DeepEqual(&i, got) {
		t.Fatal("roundtrip mismatch")
	}
	return b
}

func TestText(t *testing.T) {
	for _, s := range []string{"", "hello 世界", strings.Repeat("a", MaxTextBytes)} {
		roundtrip(t, Item{Origin: "A", UpdateID: 1, Kind: KindText, Text: s})
	}
	if _, e := EncodeItem(Item{Origin: "a", UpdateID: 1, Kind: KindText, Text: strings.Repeat("x", MaxTextBytes+1)}); e == nil {
		t.Fatal("oversized text")
	}
}

func TestImage(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	rand.New(rand.NewSource(1)).Read(img.Pix)
	var buf bytes.Buffer
	if e := png.Encode(&buf, img); e != nil {
		t.Fatal(e)
	}
	i := Item{Origin: "peer", UpdateID: 4, Kind: KindImagePNG, ImagePNG: buf.Bytes()}
	b := roundtrip(t, i)
	if len(b) < 2 {
		t.Fatal("expected chunks")
	}
	b[len(b)-1][len(b[len(b)-1])-1] ^= 1
	var r Reassembler
	for j, p := range b {
		_, e := r.Push(p)
		if (j == len(b)-1) != (e != nil) {
			t.Fatal(j, e)
		}
	}
	for _, dims := range [][2]uint32{{8193, 1}, {8192, 8192}} {
		d := bytes.Clone(buf.Bytes())
		binary.BigEndian.PutUint32(d[16:], dims[0])
		binary.BigEndian.PutUint32(d[20:], dims[1])
		binary.BigEndian.PutUint32(d[29:], crc32.ChecksumIEEE(d[12:29]))
		i.ImagePNG = d
		if _, e := EncodeItem(i); e == nil {
			t.Fatal("accepted dimension bomb")
		}
	}
	i.ImagePNG = make([]byte, MaxImageBytes+1)
	if _, e := EncodeItem(i); e == nil {
		t.Fatal("oversized PNG")
	}
}

func TestFiles(t *testing.T) {
	i := Item{Origin: "a", UpdateID: 1, Kind: KindFileList, Files: []FileEntry{{"résumé.pdf", 42}, {"zero", 0}}}
	roundtrip(t, i)
	for _, n := range []string{"../test", `C:\private\x`, "x:ads", "con.txt"} {
		i.Files[0].Name = n
		if _, e := EncodeItem(i); e == nil {
			t.Fatal(n)
		}
	}
	i.Files = make([]FileEntry, MaxFileEntries)
	for j := range i.Files {
		i.Files[j] = FileEntry{strings.Repeat("u", 240), int64(j)}
	}
	roundtrip(t, i)
	i.Files = append(i.Files, i.Files[0])
	if _, e := EncodeItem(i); e == nil {
		t.Fatal("oversized file list")
	}
}

func TestResetOrderAndIntegrity(t *testing.T) {
	i := Item{Origin: "a", UpdateID: 2, Kind: KindText, Text: strings.Repeat("a", MaxChunkPayload+1)}
	frames := roundtrip(t, i)
	var r Reassembler
	r.Push(frames[0])
	r.Reset()
	if _, e := r.Push(frames[1]); e == nil {
		t.Fatal("survived reset")
	}
	r.Push(frames[0])
	if _, e := r.Push(frames[0]); e == nil {
		t.Fatal("duplicate chunk")
	}
	for _, index := range []int{0, 1, 2, 10, 11, 15, 19} {
		r.Push(frames[0])
		p := bytes.Clone(frames[1])
		p[index] ^= 1
		if _, e := r.Push(p); e == nil {
			t.Fatal(index)
		}
	}
	i.SHA256 = sha256.Sum256(nil)
	if _, e := EncodeItem(i); e == nil {
		t.Fatal("invalid supplied hash")
	}
}

func TestEcho(t *testing.T) {
	var f EchoFilter
	i := Item{Origin: "A", UpdateID: 17, SHA256: sha256.Sum256([]byte("copy"))}
	f.Record(i, 12)
	for _, tc := range []struct {
		i    Item
		seq  uint32
		want bool
	}{{i, 0, true}, {Item{SHA256: i.SHA256}, 0, true}, {Item{}, 12, true}, {Item{SHA256: i.SHA256}, 13, false}, {Item{Origin: "B", UpdateID: 17}, 0, false}, {Item{}, 0, false}} {
		if f.Suppress(tc.i, tc.seq) != tc.want {
			t.Fatal(tc)
		}
	}
	for range 150 {
		f.Record(i, 9)
	}
	if len(f.history) > 128 {
		t.Fatal("unbounded history")
	}
	for j := range f.history {
		f.history[j].at = time.Now().Add(-time.Hour)
	}
	if f.Suppress(i, 0) {
		t.Fatal("expired echo")
	}
}
