package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"iter"

	"landremote/internal/av1"
)

// user_data_unregistered: the UUID is a format identifier, never an authorization secret.
var frameUUID = [16]byte{0xc1, 0xce, 0xe2, 0x48, 0x42, 0x95, 0x46, 0x18, 0xb1, 0x02, 0x51, 0x6d, 0x79, 0xaf, 0x43, 0xa9}
var ErrFrameTag = errors.New("invalid H.264 frame receipt")

var startCode = []byte{0, 0, 0, 1}

func prefix(b []byte) int {
	if bytes.HasPrefix(b, startCode) {
		return 4
	}
	if bytes.HasPrefix(b, startCode[1:]) {
		return 3
	}
	return 0
}

// Iterate without allocating a slice per NAL. Empty units are skipped, as
// in the Windows Annex B normalizer.
func annexBUnits(b []byte) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if len(b) == 0 {
			yield(nil, errors.New("empty Annex B sample"))
			return
		}
		for len(b) > 0 {
			p := prefix(b)
			if p == 0 {
				yield(nil, errors.New("invalid Annex B boundary"))
				return
			}
			b = b[p:]
			end := bytes.Index(b, startCode[1:])
			if end < 0 {
				end = len(b)
			} else if end > 0 && b[end-1] == 0 {
				end--
			}
			if end > 0 && !yield(b[:end], nil) {
				return
			}
			b = b[end:]
		}
	}
}

func escapeRBSP(src []byte) []byte {
	var out []byte
	zeros := 0
	for _, b := range src {
		if zeros == 2 && b <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}
func UnescapeRBSP(src []byte) ([]byte, bool) {
	out := make([]byte, 0, len(src))
	zeros := 0
	for i, b := range src {
		if zeros == 2 && b <= 3 {
			if b != 3 || i+1 >= len(src) || src[i+1] > 3 {
				return nil, false
			}
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out, true
}
func AppendNAL(out, n []byte) []byte {
	out = append(out, startCode...)
	return append(out, n...)
}

func FramePayload(tag FrameTag) []byte {
	rbsp := append([]byte{5, 48}, frameUUID[:]...)
	rbsp = binary.BigEndian.AppendUint64(rbsp, tag.Epoch)
	rbsp = binary.BigEndian.AppendUint64(rbsp, tag.Serial)
	rbsp = append(rbsp, tag.Proof[:]...)
	return escapeRBSP(append(rbsp, 0x80))
}

func AttachFrameTag(annexB []byte, tag FrameTag) ([]byte, error) {
	out := make([]byte, 0, min(len(annexB), MaxAU)+80)
	added := false
	for n, err := range annexBUnits(annexB) {
		if err != nil {
			return nil, err
		}
		if len(out)+4+len(n) > MaxAU {
			return nil, ErrFrameTag
		}
		kind := n[0] & 31
		if !added && kind >= 1 && kind <= 5 {
			out = AppendNAL(out, append([]byte{6}, FramePayload(tag)...))
			added = true
		}
		out = AppendNAL(out, n)
	}
	if !added || len(out) > MaxAU {
		return nil, ErrFrameTag
	}
	return out, nil
}

// SEI types and sizes can contain one or more 0xff extension bytes.
func seiNumber(b []byte, p *int) (int, bool) {
	n := 0
	for *p < len(b) {
		v := int(b[*p])
		*p++
		n += v
		if v != 255 {
			return n, true
		}
	}
	return 0, false
}

// Strip only our message. A different encoder may combine unrelated SEI messages
// into the very same NAL. Leave all foreign NALs, even opaque ones, untouched.
func stripSEI(n []byte, tag *FrameTag, found *bool) ([]byte, error) {
	if n[0]&31 != 6 || !bytes.Contains(n[1:], frameUUID[:]) {
		return n, nil
	}
	return stripMessages(n, 1, tag, found)
}
func stripMessages(n []byte, header int, tag *FrameTag, found *bool) ([]byte, error) {
	return stripPrivate(n, header, frameUUID, func(data []byte) error {
		if len(data) != 48 {
			return ErrFrameTag
		}
		t := FrameTag{binary.BigEndian.Uint64(data[16:]), binary.BigEndian.Uint64(data[24:]), [16]byte(data[32:])}
		if *found && t != *tag {
			return ErrFrameTag
		}
		*tag, *found = t, true
		return nil
	})
}

func stripPrivate(n []byte, header int, id [16]byte, decode func([]byte) error) ([]byte, error) {
	// Annex B trailing_zero_8bits are outside the SEI RBSP.
	body, ok := UnescapeRBSP(bytes.TrimRight(n[header:], "\x00"))
	if !ok {
		return nil, ErrFrameTag
	}
	var kept []byte
	ours := false
	for p := 0; p < len(body); {
		if p == len(body)-1 && body[p] == 0x80 {
			if !ours {
				return n, nil
			}
			if len(kept) == 0 {
				return nil, nil
			}
			return append(bytes.Clone(n[:header]), escapeRBSP(append(kept, 0x80))...), nil
		}
		start := p
		typ, ok := seiNumber(body, &p)
		if !ok {
			return nil, ErrFrameTag
		}
		size, ok := seiNumber(body, &p)
		if !ok || size > len(body)-p {
			return nil, ErrFrameTag
		}
		data := body[p : p+size]
		p += size
		if typ != 5 || !bytes.HasPrefix(data, id[:]) {
			kept = append(kept, body[start:p]...)
			continue
		}
		if err := decode(data); err != nil {
			return nil, err
		}
		ours = true
	}
	return nil, ErrFrameTag
}
func ExtractFrameTag(annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	if len(annexB) > MaxAU {
		return nil, FrameTag{}, false, ErrFrameTag
	}
	// Untagged units must pass through byte-for-byte without allocation.
	if bytes.Contains(annexB, frameUUID[:]) {
		clean = make([]byte, 0, len(annexB))
	}
	for n, e := range annexBUnits(annexB) {
		if e != nil {
			return nil, FrameTag{}, false, e
		}
		if clean == nil {
			continue
		}
		n, e = stripSEI(n, &tag, &ok)
		if e != nil {
			return nil, FrameTag{}, false, e
		}
		if len(n) > 0 {
			clean = AppendNAL(clean, n)
		}
	}
	if !ok {
		return annexB, FrameTag{}, false, nil
	}
	return clean, tag, true, nil
}

// Keep original byte ranges so foreign NALs retain even their start-code lengths.
func hevcTag(b []byte, insert *FrameTag) ([]byte, FrameTag, bool, error) {
	invalid := func() ([]byte, FrameTag, bool, error) {
		return nil, FrameTag{}, false, errors.New("invalid HEVC frame receipt")
	}
	if len(b) > MaxAU || len(b) == 0 {
		return invalid()
	}
	var out []byte
	var tag FrameTag
	found := false
	copied := 0
	for at := 0; at < len(b); {
		p := prefix(b[at:])
		if p == 0 {
			return invalid()
		}
		start := at + p
		end := len(b)
		if i := bytes.Index(b[start:], startCode[1:]); i >= 0 {
			end = start + i
			if i > 0 && b[end-1] == 0 {
				end--
			}
		}
		u := b[start:end]
		// Only single-layer HEVC with temporal_id_plus1 > 0.
		if len(u) < 3 || u[0]&0x81 != 0 || u[1]>>3 != 0 || u[1]&7 == 0 {
			return invalid()
		}
		kind := u[0] >> 1 & 63
		if insert != nil && !found && kind <= 31 {
			out = append(out, b[:at]...)
			out = AppendNAL(out, append([]byte{39 << 1, 1}, FramePayload(*insert)...))
			copied, found = at, true
		}
		if insert == nil && kind == 39 && bytes.Contains(u[2:], frameUUID[:]) {
			kept, err := stripMessages(u, 2, &tag, &found)
			if err != nil {
				return invalid()
			}
			if len(kept) != len(u) {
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
	if !found {
		if insert != nil {
			return invalid()
		}
		return b, FrameTag{}, false, nil
	}
	if len(out)+len(b)-copied > MaxAU {
		return invalid()
	}
	return append(out, b[copied:]...), tag, true, nil
}

func AttachFrameTagForCodec(codec string, au []byte, tag FrameTag) ([]byte, error) {
	switch codec {
	case "", "h264":
		return AttachFrameTag(au, tag)
	case "hevc":
		b, _, _, err := hevcTag(au, &tag)
		return b, err
	case "av1":
		return av1.AttachFrameTag(au, frameUUID, tag.Epoch, tag.Serial, tag.Proof)
	}
	return nil, errors.New("unsupported frame receipt codec")
}

func ExtractFrameTagForCodec(codec string, au []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	switch codec {
	case "", "h264":
		return ExtractFrameTag(au)
	case "hevc":
		return hevcTag(au, nil)
	case "av1":
		clean, tag.Epoch, tag.Serial, tag.Proof, ok, err = av1.ExtractFrameTag(au, frameUUID)
		return
	}
	return nil, FrameTag{}, false, errors.New("unsupported frame receipt codec")
}
