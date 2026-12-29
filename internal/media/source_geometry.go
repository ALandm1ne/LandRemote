package media

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// SHA-256("landremote-source-geometry-v1")[:16], version and variant set.
var geometryUUID = [16]byte{0x18, 0xd9, 0x36, 0x6f, 0xc9, 0x09, 0x53, 0x60, 0xa4, 0x5f, 0x5d, 0x74, 0xff, 0x0a, 0x95, 0xb8}
var ErrSourceGeometry = errors.New("invalid source geometry")

const SourceGeometryBodySize = 4 + 2*8 + 10*4

type SourceGeometry struct {
	SourceRevision, DisplayRevision        uint64
	CaptureX, CaptureY                     int32
	CaptureW, CaptureH, EncodedW, EncodedH uint32
	VideoX, VideoY, VideoW, VideoH         uint32
}

func (g SourceGeometry) Valid() bool {
	return g.SourceRevision != 0 && g.DisplayRevision != 0 && g.CaptureW != 0 && g.CaptureH != 0 &&
		g.VideoW != 0 && g.VideoH != 0 && g.VideoW <= g.EncodedW && g.VideoH <= g.EncodedH &&
		g.VideoX <= g.EncodedW-g.VideoW && g.VideoY <= g.EncodedH-g.VideoH
}

func EncodeSourceGeometry(g SourceGeometry) ([]byte, error) {
	if !g.Valid() {
		return nil, ErrSourceGeometry
	}
	b := make([]byte, 4, SourceGeometryBodySize)
	b[0] = 1
	return binary.Append(b, binary.BigEndian, g)
}
func DecodeSourceGeometry(b []byte) (SourceGeometry, error) {
	var g SourceGeometry
	if len(b) != SourceGeometryBodySize || binary.BigEndian.Uint32(b) != 1<<24 {
		return g, ErrSourceGeometry
	}
	if _, err := binary.Decode(b[4:], binary.BigEndian, &g); err != nil || !g.Valid() {
		return SourceGeometry{}, ErrSourceGeometry
	}
	return g, nil
}
func AttachSourceGeometry(b []byte, g SourceGeometry) ([]byte, error) {
	return AttachSourceGeometryForCodec("h264", b, g)
}
func ExtractSourceGeometry(b []byte) ([]byte, SourceGeometry, bool, error) {
	return ExtractSourceGeometryForCodec("h264", b)
}
func AttachSourceGeometryForCodec(codec string, b []byte, g SourceGeometry) ([]byte, error) {
	body, err := EncodeSourceGeometry(g)
	if err != nil {
		return nil, err
	}
	rbsp := append([]byte{5, 16 + SourceGeometryBodySize}, geometryUUID[:]...)
	rbsp = append(rbsp, body...)
	header := []byte{6}
	if codec == "hevc" {
		header = []byte{39 << 1, 1}
	}
	sei := AppendNAL(nil, append(header, escapeRBSP(append(rbsp, 0x80))...))
	out, _, _, err := geometrySEI(codec, b, sei)
	return out, err
}
func ExtractSourceGeometryForCodec(codec string, b []byte) ([]byte, SourceGeometry, bool, error) {
	return geometrySEI(codec, b, nil)
}

// Copy untouched spans verbatim, including mixed Annex B prefix lengths.
func geometrySEI(codec string, b, insert []byte) ([]byte, SourceGeometry, bool, error) {
	bad := func() ([]byte, SourceGeometry, bool, error) { return nil, SourceGeometry{}, false, ErrSourceGeometry }
	hevc := codec == "hevc"
	if !hevc && codec != "" && codec != "h264" || len(b) == 0 || len(b)+len(insert) > MaxAU {
		return bad()
	}
	var out []byte
	var g SourceGeometry
	found, added := false, false
	copied := 0
	for at := 0; at < len(b); {
		p := prefix(b[at:])
		if p == 0 {
			return bad()
		}
		start, end := at+p, len(b)
		if i := bytes.Index(b[start:], startCode[1:]); i >= 0 {
			end = start + i
			if i > 0 && b[end-1] == 0 {
				end--
			}
		}
		n := b[start:end]
		if len(n) == 0 || n[0]&128 != 0 {
			return bad()
		}
		kind := n[0] & 31
		header, sei, vcl := 1, kind == 6, kind >= 1 && kind <= 5
		if hevc {
			if len(n) < 3 || n[0]&1 != 0 || n[1]>>3 != 0 || n[1]&7 == 0 {
				return bad()
			}
			kind = n[0] >> 1 & 63
			header, sei, vcl = 2, kind == 39 || kind == 40, kind <= 31
		}
		if insert != nil && !added && vcl {
			out = append(out, b[:at]...)
			out = append(out, insert...)
			copied, added = at, true
		}
		if sei && bytes.Contains(n[header:], geometryUUID[:]) {
			kept, err := stripPrivate(n, header, geometryUUID, func(data []byte) error {
				if found || insert != nil {
					return ErrSourceGeometry
				}
				var err error
				g, err = DecodeSourceGeometry(data[16:])
				found = true
				return err
			})
			if err != nil {
				return bad()
			}
			if len(kept) != len(n) {
				out = append(out, b[copied:at]...)
				if len(kept) > 0 {
					out = append(out, b[at:start]...)
					out = append(out, kept...)
				}
				copied = end
			}
		}
		at = end
	}
	if insert != nil && !added {
		return bad()
	}
	if !found && !added {
		return b, g, false, nil
	}
	return append(out, b[copied:]...), g, found, nil
}
