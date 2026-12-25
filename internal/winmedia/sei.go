package winmedia

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// user_data_unregistered: the UUID is a format identifier, never an authorization secret.
var frameUUID = [16]byte{0xc1, 0xce, 0xe2, 0x48, 0x42, 0x95, 0x46, 0x18, 0xb1, 0x02, 0x51, 0x6d, 0x79, 0xaf, 0x43, 0xa9}
var errFrameTag = errors.New("invalid H.264 frame receipt")

type FrameTag struct {
	Epoch, Serial uint64
	Proof         [16]byte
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
func unescapeRBSP(src []byte) ([]byte, bool) {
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
func addNAL(out, n []byte) []byte { out = append(out, startCode...); return append(out, n...) }
func framePayload(tag FrameTag) []byte {
	rbsp := append([]byte{5, 48}, frameUUID[:]...)
	rbsp = binary.BigEndian.AppendUint64(rbsp, tag.Epoch)
	rbsp = binary.BigEndian.AppendUint64(rbsp, tag.Serial)
	rbsp = append(rbsp, tag.Proof[:]...)
	return escapeRBSP(append(rbsp, 0x80))
}

func AttachFrameTag(annexB []byte, tag FrameTag) ([]byte, error) {
	ns, e := splitAnnexB(annexB)
	if e != nil {
		return nil, e
	}
	out := make([]byte, 0, len(annexB)+80)
	added := false
	for _, n := range ns {
		kind := n[0] & 31
		if !added && kind >= 1 && kind <= 5 {
			out = addNAL(out, append([]byte{6}, framePayload(tag)...))
			added = true
		}
		out = addNAL(out, n)
	}
	if !added || len(out) > MaxAU {
		return nil, errFrameTag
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
	// Annex B trailing_zero_8bits are outside the SEI RBSP.
	body, ok := unescapeRBSP(bytes.TrimRight(n[header:], "\x00"))
	if !ok {
		return nil, errFrameTag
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
			return nil, errFrameTag
		}
		size, ok := seiNumber(body, &p)
		if !ok || size > len(body)-p {
			return nil, errFrameTag
		}
		data := body[p : p+size]
		p += size
		if typ != 5 || !bytes.HasPrefix(data, frameUUID[:]) {
			kept = append(kept, body[start:p]...)
			continue
		}
		if size != 48 {
			return nil, errFrameTag
		}
		t := FrameTag{binary.BigEndian.Uint64(data[16:]), binary.BigEndian.Uint64(data[24:]), [16]byte(data[32:])}
		if *found && t != *tag {
			return nil, errFrameTag
		}
		*tag = t
		*found = true
		ours = true
	}
	return nil, errFrameTag
}
func ExtractFrameTag(annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	if len(annexB) > MaxAU {
		return nil, FrameTag{}, false, errFrameTag
	}
	ns, e := splitAnnexB(annexB)
	if e != nil {
		return nil, FrameTag{}, false, e
	}
	for i, n := range ns {
		ns[i], e = stripSEI(n, &tag, &ok)
		if e != nil {
			return nil, FrameTag{}, false, e
		}
	}
	if !ok {
		return annexB, FrameTag{}, false, nil
	}
	clean = make([]byte, 0, len(annexB))
	for _, n := range ns {
		if len(n) > 0 {
			clean = addNAL(clean, n)
		}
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
		if !validHEVCNAL(u) {
			return invalid()
		}
		kind := hevcType(u)
		if insert != nil && !found && kind <= 31 {
			out = append(out, b[:at]...)
			out = addNAL(out, append([]byte{39 << 1, 1}, framePayload(*insert)...))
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

func AttachFrameTagForCodec(codec string, annexB []byte, tag FrameTag) ([]byte, error) {
	switch codec {
	case "", "h264":
		return AttachFrameTag(annexB, tag)
	case "hevc":
		b, _, _, err := hevcTag(annexB, &tag)
		return b, err
	}
	return nil, errors.New("unsupported frame receipt codec")
}

func ExtractFrameTagForCodec(codec string, annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	switch codec {
	case "", "h264":
		return ExtractFrameTag(annexB)
	case "hevc":
		return hevcTag(annexB, nil)
	}
	return nil, FrameTag{}, false, errors.New("unsupported frame receipt codec")
}

// A decoder may buffer / reorder its output. Never credit the last pushed AU for
// pixels from another timestamp. Pending receipts cannot grow without bound.
type frameReceipts struct {
	entries [64]struct {
		ts    int64
		tag   FrameTag
		valid bool
	}
	next int
}

func (r *frameReceipts) put(ts int64, t FrameTag) {
	e := &r.entries[r.next]
	e.ts, e.tag, e.valid = ts, t, true
	r.next = (r.next + 1) % len(r.entries)
}
func (r *frameReceipts) take(ts int64) (FrameTag, bool) {
	for i := range r.entries {
		e := &r.entries[i]
		if e.valid && e.ts == ts {
			e.valid = false
			return e.tag, true
		}
	}
	return FrameTag{}, false
}
