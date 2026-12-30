package dropwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"landremote/internal/clipboardwire"
)

var (
	testRef     = clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 2, Generation: 3}
	testOffer   = clipboardwire.FileOffer{OfferID: testRef, Entries: []clipboardwire.FileDescriptorEntry{{Name: "a", Size: 1}}}
	testRequest = clipboardwire.FileContentPullReq{OfferID: testRef, RequestID: 1, Length: 1}
	testPolicy  = Policy{1, 1, FilesAllowed | OrdinaryDesktop | DirectoryDropAllowed | VirtualDropAllowed}
)

func prep(t *testing.T, o clipboardwire.FileOffer, routes uint8) Prepare {
	t.Helper()
	p := Prepare{SourceGrant: 1, TargetGrant: 1, SourceID: 3, GeometryRevision: 2, CaptureSerial: 4,
		TransferID: 5, X: 1, Y: 2, AllowedRoutes: routes, AllowedEffects: EffectCopy}
	if err := p.BindOffer(o); err != nil {
		t.Fatal(err)
	}
	return p
}

func hexBytes(t *testing.T, v string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(v, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWireGolden(t *testing.T) {
	const ref = "01000000000000000000000000000000 0000000000000002 0000000000000003"
	const grants = "0000000000000001 0000000000000001 "
	const ready = grants + "0000000000000005 0201000000000000"
	const metadata = "0000000000000000000001 0000000000000001 00000000 0000000000000000 00 0001 61"
	digest := fmt.Sprintf("%x", sha256.Sum256(hexBytes(t, metadata)))
	frames, err := clipboardwire.EncodeFileOffer(testOffer)
	if err != nil {
		t.Fatal(err)
	}
	r := Ready{1, 1, 5, RouteVirtualOLE, EffectCopy}
	for _, tc := range []struct {
		op       uint8
		body     Body
		payload  string
		reserved int
	}{
		{1, testGeometry, "0000000000000002 0000000000000003 0000000000000004 0000000c 0000000a " +
			"00000001 00000002 0000000a 00000006 fffffff6 fffffffa 0000000a 00000006 00000003", 0},
		{2, GeometryInvalidate{2, 3, 6}, "0000000000000002 0000000000000003 0006000000000000", 6},
		{3, Policy{1, 1, 11}, grants + "0000000b 00000000", 4},
		{0x10, prep(t, testOffer, 3), grants + "0000000000000003 0000000000000002 0000000000000004 0000000000000005 " +
			"00000001 00000002 00010301 0000000000000001 " + ref + " " + digest, 0},
		{0x11, OfferFrame(frames[0]), "02100000 " + ref + " 0000000000000000 00000023 00000000 " + digest + " " + metadata, 0},
		{0x12, r, ready, 6},
		{0x13, Commit(r), ready, 6},
		{0x14, testRequest, "02110000 " + ref + " 0000000000000001 00000000 0000000000000000 00000001", 0},
		{0x15, Result{State: StateRejected, Reason: ReasonUnsupported, HRESULT: 0x80070490},
			"01000002 00000000 80070490 00000000 0000000000000000 00000000 00000000", 4},
		{0x16, Cancel{ReasonCancelledByUser}, "000e000000000000", 6},
		{0x17, DiskRoute{5, 1, 15000}, "0000000000000005 0000000000000001 00003a98 00000000", 4},
		{0x18, ExtractDone{State: StateUnknown, Route: RouteVirtualOLE, Reason: ReasonResultUnknown},
			"09020015 00000000 00000000 00000000 0000000000000000 00000000 00000000", 4},
		{0x19, ContentOpen{1, 2}, "0000000000000001 0000000000000002", 0},
	} {
		t.Run(fmt.Sprintf("%02x", tc.op), func(t *testing.T) {
			id := uint64(1)
			if tc.op <= OpPolicy {
				id = 0
			}
			b, err := Encode(1, id, 1, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			payload := hexBytes(t, tc.payload)
			gold := fmt.Sprintf("01%02x0000 %08x 0000000000000001 %016x 0000000000000001 ", tc.op, len(payload), id)
			if !bytes.Equal(b, append(hexBytes(t, gold), payload...)) {
				t.Fatalf("wrong encoding %x", b)
			}
			h, body, err := Decode(b)
			if err != nil || h.Opcode != tc.op || !reflect.DeepEqual(body, tc.body) {
				t.Fatalf("decode %+v %+v %v", h, body, err)
			}
			if _, err := Encode(1, 1-id, 1, tc.body); err == nil {
				t.Error("operation scope bypass")
			}
			for i := range tc.reserved {
				bad := bytes.Clone(b)
				bad[len(bad)-1-i] = 1
				if _, _, err := Decode(bad); err == nil {
					t.Errorf("accepted reserved byte %d", i)
				}
			}
			for i := 0; i < len(b); i++ {
				if _, _, err := Decode(b[:i]); err == nil {
					t.Fatalf("accepted truncation at %d", i)
				}
			}
			if _, _, err := Decode(append(b, 0)); err == nil {
				t.Error("accepted trailing byte")
			}
		})
	}
}

func TestWireRejectsMalformedHeaders(t *testing.T) {
	b, err := Encode(1, 0, 1, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{0, 1, 2, 3, 4, 5, 6, 7, 15, 23, 31} {
		changed := bytes.Clone(b)
		changed[index] ^= 1
		if _, _, err := Decode(changed); err == nil {
			t.Errorf("accepted malformed byte %d", index)
		}
	}
	b[1] = 0x7f
	if _, _, err := Decode(b); err == nil {
		t.Error("unknown opcode")
	}
	for _, bad := range []Body{
		nil, Policy{1, 1, 16}, Policy{0, 1, 0}, Ready{1, 1, 1, 1, 2}, Ready{1, 1, 1, 3, 1},
		ContentOpen{1, 0}, DiskRoute{1, 1, 14999}, DiskRoute{2, 1, 15000}, DiskRoute{1<<63 | 1, 1, 15000},
		Cancel{24}, GeometryInvalidate{1, 2, 24}, OfferFrame(nil), OfferFrame(make([]byte, 12373)),
	} {
		if _, err := Encode(1, 1, 1, bad); err == nil {
			t.Errorf("accepted invalid %+v", bad)
		}
	}
	if _, err := Encode(1, 2, 1, Cancel{1}); err == nil {
		t.Error("even operation")
	}
	if _, err := Encode(1, math.MaxUint64, math.MaxUint64, Cancel{1}); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareBindingLimits(t *testing.T) {
	o := clipboardwire.FileOffer{OfferID: testRef}
	for i := range 256 {
		o.Entries = append(o.Entries, clipboardwire.FileDescriptorEntry{
			Name: fmt.Sprintf("%03d%s", i, strings.Repeat("界", 251)), Size: clipboardwire.MaxFileBytes / 256,
		})
	}
	p := prep(t, o, RouteVirtualOLE)
	if p.EntryCount != 256 || p.TotalBytes != 1<<40 {
		t.Fatal(p)
	}
	frames, err := clipboardwire.EncodeFileOffer(o)
	if err != nil {
		t.Fatal(err)
	}
	s := session(t)
	step(t, s, Viewer, 1, p)
	split := false
	for i, b := range frames {
		split = split || (i > 0 && !utf8.RuneStart(b[metadataOffset]))
		e := step(t, s, Viewer, 1, OfferFrame(b))
		if i == len(frames)-1 {
			if e.Offer == nil || !reflect.DeepEqual(o, *e.Offer) {
				t.Fatal("bad assembled offer")
			}
		} else if e.Offer != nil {
			t.Fatal("partial publication")
		}
	}
	if !split {
		t.Fatal("test needs a split UTF-8 name")
	}
	disk := p
	disk.AllowedRoutes |= RouteDirectory
	if disk.ValidateOffer(o) == nil {
		t.Fatal("silently truncated long names")
	}
	o.Entries[0].Size++
	if p.BindOffer(o) == nil {
		t.Fatal("total over 1 TiB")
	}
	o.Entries[0].Size--
	o.Entries = append(o.Entries, clipboardwire.FileDescriptorEntry{Name: "extra"})
	if p.BindOffer(o) == nil {
		t.Fatal("257 entries")
	}
	for _, entry := range []clipboardwire.FileDescriptorEntry{
		{Name: "f/child"}, {Name: "folder", Attributes: clipboardwire.FileAttributeDirectory},
	} {
		if p.BindOffer(clipboardwire.FileOffer{OfferID: testRef, Entries: []clipboardwire.FileDescriptorEntry{entry}}) == nil {
			t.Fatal("non-flat offer")
		}
	}
	alternate := testOffer
	alternate.Format, alternate.TextLen = clipboardwire.FormatUTF8, 1
	if p.BindOffer(alternate) == nil {
		t.Fatal("clipboard alternative in drop")
	}
}

func TestPrepareRejectsFieldChanges(t *testing.T) {
	p := prep(t, testOffer, RouteDirectory)
	for _, change := range []func(*Prepare){
		func(p *Prepare) { p.TotalBytes++ }, func(p *Prepare) { p.MetadataSHA256[31]++ },
		func(p *Prepare) { p.EntryCount++ }, func(p *Prepare) { p.OfferRef.Generation++ },
		func(p *Prepare) { p.SourceGrant = 0 }, func(p *Prepare) { p.TargetGrant = 0 },
		func(p *Prepare) { p.TransferID = 2 }, func(p *Prepare) { p.TransferID = math.MaxUint64 },
		func(p *Prepare) { p.AllowedRoutes = 4 }, func(p *Prepare) { p.AllowedEffects = 2 },
	} {
		q := p
		change(&q)
		if q.ValidateOffer(testOffer) == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}

func FuzzDecode(f *testing.F) {
	for _, body := range []Body{testGeometry, testRequest, Cancel{1}, ContentOpen{2, 3}} {
		op := uint64(1)
		if body == testGeometry {
			op = 0
		}
		b, _ := Encode(1, op, 1, body)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) >= HeaderSize {
			b = bytes.Clone(b)
			binary.BigEndian.PutUint32(b[4:], uint32(len(b)-HeaderSize))
		}
		h, m, err := Decode(b)
		if err != nil {
			return
		}
		encoded, err := Encode(h.Epoch, h.Operation, h.Sequence, m)
		if err != nil || !bytes.Equal(encoded, b) {
			t.Fatal("noncanonical frame")
		}
	})
}
