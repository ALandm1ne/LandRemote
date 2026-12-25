package clipboardwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestFileDescriptorNames(t *testing.T) {
	for _, name := range []string{
		"", ".", "..", "../x", "a/./b", "a/../b", "a//b", "a/", "/x", "a\\b",
		"\\\\host\\share", "//host/share", "\\\\?\\C:\\x", "C:x", "C:/x", "d/x:y",
		"x. ", "d./x", "a /x", "x\x00", "\x1f", "\xff", "a\nb", "a*", "a?", "a\"", "|", "a<b>",
		"cOn", "x/nul.txt", "COM1.foo.zip", "lpt9  .doc", "PRN/x", "aux", "CONIN$.a",
		"conout$", "d/COM¹", "lPt².doc", "Com³", "CLOCK$",
		strings.Repeat("x", 256), strings.Repeat("📎", 128), "abcd/" + strings.Repeat("界", 255),
	} {
		if ValidateFileDescriptors([]FileDescriptorEntry{{Name: name}}) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"COM", "COM10", "COM1a", "LPTx", ".gitignore", "d/e/名前📎", "abc/" + strings.Repeat("界", 255)} {
		if err := ValidateFileDescriptors([]FileDescriptorEntry{{Name: name}}); err != nil {
			t.Errorf("rejected %q: %v", name, err)
		}
	}
}

func TestFileDescriptorLimits(t *testing.T) {
	for i, entries := range [][]FileDescriptorEntry{
		nil, make([]FileDescriptorEntry, MaxFileEntries+1),
		{{Name: "a", Size: -1}}, {{Name: "a", Size: MaxFileBytes + 1}},
		{{Name: "a", Size: 1}, {Name: "b", Size: MaxFileBytes}},
		{{Name: "a", Attributes: FileAttributeDirectory, Size: 1}},
		{{Name: "a", Attributes: FileAttributeDirectory, Fingerprint: [32]byte{1}}},
		{{Name: "a", Attributes: 0x400}}, {{Name: "a", Attributes: 0x81}}, {{Name: "a", LastWriteTime: 1 << 63}},
		{{Name: "a/b"}, {Name: "A/B"}}, {{Name: "a/b/c"}, {Name: "A"}}, {{Name: "a/b"}, {Name: "a/B/c"}},
	} {
		if err := ValidateFileDescriptors(entries); err == nil {
			t.Errorf("accepted group %d", i)
		}
	}
	o := FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{
		{Name: "folder/x", Size: MaxFileBytes, Attributes: 0x80},
		{Name: "folder", Attributes: FileAttributeDirectory | 1},
	}}
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	for i, change := range []func(*FileOffer){
		func(m *FileOffer) { m.OfferID.Origin = [16]byte{} },
		func(m *FileOffer) { m.OfferID.Generation = 0 },
		func(m *FileOffer) { m.OfferID.UpdateID = 0 },
		func(m *FileOffer) { m.Format = 4 },
		func(m *FileOffer) { m.TextLen = 1 },
		func(m *FileOffer) { m.Format = FormatUTF8; m.TextLen = MaxTextBytes + 1 },
		func(m *FileOffer) { m.Format = FormatPNG },
		func(m *FileOffer) { m.Format = FormatPNG; m.PNGLen = MaxPNGBytesV2 + 1 },
		func(m *FileOffer) { m.Entries = nil },
	} {
		bad := o
		change(&bad)
		if b, err := EncodeFileOffer(bad); err == nil || b != nil {
			t.Errorf("encoded invalid offer %d", i)
		}
	}
}

func TestFileOfferChunking(t *testing.T) {
	o := FileOffer{OfferID: testRef, Format: FormatPNG | FormatUTF8, TextLen: MaxTextBytes, PNGLen: MaxPNGBytesV2}
	for i := range MaxFileEntries {
		o.Entries = append(o.Entries, FileDescriptorEntry{
			Name: fmt.Sprintf("%03d/%s", i, strings.Repeat("界", 255)), Size: MaxFileBytes / MaxFileEntries,
			Attributes: 0x20, LastWriteTime: 133762109123456789, Fingerprint: [32]byte{1, byte(i)},
		})
	}
	frames, err := EncodeFileOffer(o)
	if err != nil || len(frames) < 2 {
		t.Fatal(len(frames), err)
	}
	var a FileOfferAssembler
	for i, b := range frames {
		if len(b) > MaxWireMessageBytes || len(b) > HeaderSize+offerChunkPrefix+MaxChunkPayload ||
			b[0] != Version2 || b[1] != byte(OpFileOffer) || binary.BigEndian.Uint32(b[HeaderSize+4:]) != uint32(i*MaxChunkPayload) {
			t.Fatal("bad offer frame", i)
		}
		if _, err := DecodeV2(b); err == nil {
			t.Fatal("legacy decoder accepted file offer")
		}
		got, err := a.Push(bytes.Clone(b))
		if err != nil || (got != nil) != (i == len(frames)-1) {
			t.Fatal(i, err)
		}
		if got != nil && (!reflect.DeepEqual(got, &o) || a.data != nil) {
			t.Fatal("offer mismatch or retained assembly")
		}
	}
	for _, index := range []int{0, 1, 2, 3, 4, 20, 28, 36, HeaderSize + 3, HeaderSize + 7, HeaderSize + 8} {
		if _, err := a.Push(frames[0]); err != nil {
			t.Fatal(err)
		}
		b := bytes.Clone(frames[1])
		b[index] ^= 1
		if _, err := a.Push(b); err == nil || a.data != nil {
			t.Fatal("accepted changed header", index)
		}
	}
	if _, err := a.Push(frames[0]); err != nil {
		t.Fatal(err)
	}
	a.Reset()
	if _, err := a.Push(frames[1]); err == nil || a.data != nil {
		t.Fatal("continued a discarded group")
	}
}

// Simulate a peer constructing a hostile descriptor with a valid metadata hash.
func fileOfferTestFrame(p []byte) []byte {
	b := appendFileHeader(nil, OpFileOffer, testRef, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
	b = binary.BigEndian.AppendUint32(b, 0)
	sum := sha256.Sum256(p)
	b = append(b, sum[:]...)
	return append(b, p...)
}

func TestMalformedFileOffer(t *testing.T) {
	frames, err := EncodeFileOffer(FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{{Name: "safe", Fingerprint: [32]byte{9}}}})
	if err != nil {
		t.Fatal(err)
	}
	frame := frames[0]
	var a FileOfferAssembler
	reject := func(b []byte) {
		t.Helper()
		if got, err := a.Push(b); err == nil || got != nil || a.data != nil {
			t.Fatalf("accepted malformed offer of %d bytes", len(b))
		}
	}
	for i := range frame {
		reject(frame[:i])
	}
	b := bytes.Clone(frame)
	b[len(b)-1] ^= 1
	reject(b)
	binary.BigEndian.PutUint32(b[HeaderSize:], ^uint32(0))
	reject(b)
	p := frame[HeaderSize+offerChunkPrefix:]
	for i := range p {
		reject(fileOfferTestFrame(p[:i]))
	}
	reject(fileOfferTestFrame(append(bytes.Clone(p), 0)))
	for _, index := range []int{0, 1, 5, 9, offerPrefix, offerPrefix + 8, offerPrefix + 12, offerPrefix + 20, offerPrefix + 21} {
		b := bytes.Clone(p)
		b[index] = 255
		reject(fileOfferTestFrame(b))
	}
	for _, bad := range []string{"../x", "CON.", "C:/x", "NUL ", "/abs", "x\x00yz"} {
		b := bytes.Clone(p)
		copy(b[len(b)-4:], bad)
		reject(fileOfferTestFrame(b))
	}
	b = bytes.Clone(p)
	clear(b[offerPrefix+entryPrefix : len(b)-4])
	reject(fileOfferTestFrame(b))
}

func FuzzFileOffer(f *testing.F) {
	o := FileOffer{OfferID: testRef, Format: FormatUTF8, Entries: []FileDescriptorEntry{
		{Name: "d", Attributes: FileAttributeDirectory}, {Name: "d/文📎", Size: 1 << 34, Fingerprint: [32]byte{7}},
	}}
	frames, err := EncodeFileOffer(o)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(frames[0])
	f.Add(frames[0][HeaderSize+offerChunkPrefix:])
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		check := func(frame []byte) {
			var a FileOfferAssembler
			got, err := a.Push(frame)
			if err != nil && (got != nil || a.data != nil) || cap(a.data) > maxFileOfferBytes {
				t.Fatal("invalid partial state")
			}
			if got != nil {
				enc, err := EncodeFileOffer(*got)
				if err != nil || len(enc) != 1 || !bytes.Equal(enc[0], frame) {
					t.Fatal("noncanonical file offer")
				}
			}
		}
		check(b)
		// Also reach the inner decoder when mutations invalidate the hash.
		if len(b) <= MaxChunkPayload {
			check(fileOfferTestFrame(b))
		}
	})
}
