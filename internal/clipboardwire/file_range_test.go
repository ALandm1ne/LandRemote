package clipboardwire

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"testing"
)

func sampleFilePullReq() FileContentPullReq {
	return FileContentPullReq{
		OfferID: testRef, RequestID: 13, FileIndex: 7,
		Offset: 0x102030405, Length: MaxChunkPayload + 1,
	}
}

func TestFileRangeLayout(t *testing.T) {
	r := sampleFilePullReq()
	digest := [32]byte{0: 1, 31: 7}
	for _, tc := range []struct {
		m      FileFrame
		op     Opcode
		suffix []byte
	}{
		{r, OpFilePull, nil},
		{FileContentPullResp{r, digest}, OpFileResp, digest[:]},
		{FileContentPullChunk{r, 0, make([]byte, MaxChunkPayload)}, OpFileChunk, make([]byte, MaxChunkPayload+4)},
		{FileContentPullChunk{r, MaxChunkPayload, []byte{42}}, OpFileChunk, []byte{0, 0, 0x30, 0, 42}},
		{FileContentPullCancel{r, CodeTimeout}, OpFileCancel, []byte{byte(CodeTimeout)}},
	} {
		b, err := EncodeFileFrame(tc.m)
		if err != nil || len(b) != 60+len(tc.suffix) || len(b) > MaxWireMessageBytes ||
			(tc.op != OpFileChunk && len(b) > MaxControlBytes) {
			t.Fatal(tc.op, len(b), err)
		}
		if !bytes.Equal(b[:4], []byte{Version2, byte(tc.op), 0, 0}) ||
			!bytes.Equal(b[4:20], testRef.Origin[:]) || binary.BigEndian.Uint64(b[20:]) != testRef.UpdateID ||
			binary.BigEndian.Uint64(b[28:]) != testRef.Generation || binary.BigEndian.Uint64(b[36:]) != r.RequestID ||
			!bytes.Equal(b[44:60], []byte{0, 0, 0, 7, 0, 0, 0, 1, 2, 3, 4, 5, 0, 0, 0x30, 1}) || !bytes.Equal(b[60:], tc.suffix) {
			t.Fatalf("opcode %d has wrong layout", tc.op)
		}
		m, err := DecodeFileFrame(b)
		if err != nil || !reflect.DeepEqual(m, tc.m) || m.Request() != r {
			t.Fatal(tc.op, err)
		}
		if c, ok := m.(FileContentPullChunk); ok && (&c.Data[0] != &b[64] || cap(c.Data) != len(c.Data)) {
			t.Fatal("chunk did not borrow an exact-capacity slice")
		}
		if _, err := DecodeV2(b); err == nil {
			t.Fatal("legacy decoder accepted a file frame")
		}
		for i := range len(b) {
			if _, err := DecodeFileFrame(b[:i]); err == nil {
				t.Fatal("truncation", tc.op, i)
			}
		}
		if _, err := DecodeFileFrame(append(b, 0)); err == nil {
			t.Fatal("trailing byte", tc.op)
		}
	}
}

func TestFileRangeBinding(t *testing.T) {
	o := FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{
		{Name: "folder", Attributes: FileAttributeDirectory},
		{Name: "folder/file", Size: MaxFileBytes},
		{Name: "empty"},
	}}
	r := FileContentPullReq{
		OfferID: o.OfferID, RequestID: math.MaxUint64, FileIndex: 1,
		Offset: MaxFileBytes - MaxFileRangeBytes, Length: MaxFileRangeBytes,
	}
	if err := r.ValidateFor(o); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*FileContentPullReq){
		func(r *FileContentPullReq) { r.FileIndex = 0 },
		func(r *FileContentPullReq) { r.FileIndex = 2 },
		func(r *FileContentPullReq) { r.FileIndex = 3 },
		func(r *FileContentPullReq) { r.OfferID.Generation++ },
		func(r *FileContentPullReq) { r.OfferID.UpdateID++ },
		func(r *FileContentPullReq) { r.OfferID.Origin[1]++ },
	} {
		bad := r
		change(&bad)
		if bad.Validate() != nil || bad.ValidateFor(o) == nil {
			t.Fatal("wrong binding", bad)
		}
	}
	o.Entries[1].Size--
	if r.ValidateFor(o) == nil {
		t.Fatal("range extends past declared EOF")
	}
}

func TestInvalidFileRanges(t *testing.T) {
	r := sampleFilePullReq()
	for i, change := range []func(*FileContentPullReq){
		func(r *FileContentPullReq) { r.OfferID.Origin = [16]byte{} },
		func(r *FileContentPullReq) { r.OfferID.Generation = 0 },
		func(r *FileContentPullReq) { r.OfferID.UpdateID = 0 },
		func(r *FileContentPullReq) { r.RequestID = 0 },
		func(r *FileContentPullReq) { r.FileIndex = MaxFileEntries },
		func(r *FileContentPullReq) { r.FileIndex = math.MaxUint32 },
		func(r *FileContentPullReq) { r.Offset = -1 },
		func(r *FileContentPullReq) { r.Offset = math.MaxInt64 },
		func(r *FileContentPullReq) { r.Offset = MaxFileBytes - int64(r.Length) + 1 },
		func(r *FileContentPullReq) { r.Length = 0 },
		func(r *FileContentPullReq) { r.Length = MaxFileRangeBytes + 1 },
	} {
		bad := r
		change(&bad)
		if _, err := EncodeFileFrame(bad); err == nil {
			t.Fatal("encoded bad range", i)
		}
	}
	for i, m := range []FileFrame{
		nil, (*FileContentPullReq)(nil),
		FileContentPullCancel{r, 0}, FileContentPullCancel{r, CodeBusy + 1},
		FileContentPullChunk{r, 0, nil}, FileContentPullChunk{r, 0, make([]byte, MaxChunkPayload-1)},
		FileContentPullChunk{r, 0, make([]byte, MaxChunkPayload+1)},
		FileContentPullChunk{r, 1, make([]byte, MaxChunkPayload)},
		FileContentPullChunk{r, MaxChunkPayload, []byte{1, 2}},
		FileContentPullChunk{r, r.Length, nil},
		FileContentPullChunk{r, math.MaxUint32, []byte{1}},
	} {
		if _, err := EncodeFileFrame(m); err == nil {
			t.Fatal("encoded malformed frame", i)
		}
	}
	b, err := EncodeFileFrame(FileContentPullChunk{r, MaxChunkPayload, []byte{42}})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 1, 2, 3, 44, 48, 56, 60, 63} {
		bad := bytes.Clone(b)
		bad[i] = 0xff
		if _, err := DecodeFileFrame(bad); err == nil {
			t.Fatal("accepted invalid byte", i)
		}
	}
	for _, interval := range [][2]int{{4, 20}, {20, 28}, {28, 36}, {36, 44}, {56, 60}} {
		bad := bytes.Clone(b)
		clear(bad[interval[0]:interval[1]])
		if _, err := DecodeFileFrame(bad); err == nil {
			t.Fatal("accepted zero field", interval)
		}
	}
	b[1], b[60] = byte(OpFileCancel), byte(CodeBusy+1)
	if _, err := DecodeFileFrame(b[:61]); err == nil {
		t.Fatal("accepted invalid cancel code")
	}
}

func FuzzFileRange(f *testing.F) {
	r := sampleFilePullReq()
	for _, m := range []FileFrame{
		r, FileContentPullResp{r, [32]byte{1}},
		FileContentPullChunk{r, MaxChunkPayload, []byte{42}}, FileContentPullCancel{r, CodeBusy},
	} {
		b, err := EncodeFileFrame(m)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := DecodeFileFrame(b)
		if err != nil {
			return
		}
		got, err := EncodeFileFrame(m)
		if err != nil || len(b) > MaxWireMessageBytes || !bytes.Equal(got, b) {
			t.Fatal("noncanonical file frame")
		}
	})
}
