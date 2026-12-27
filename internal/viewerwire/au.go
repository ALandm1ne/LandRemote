package viewerwire

import (
	"bytes"
	"encoding/binary"
	"errors"

	"landremote/internal/media"
)

const (
	AU2HeaderSize = 48
	flagTagged    = 1
	flagIDR       = 2
)

// An access unit starts with an Annex B prefix and a NAL header. Parsing
// parameter sets and enforcing decoder budgets belongs to the media layer.
func annexB(b []byte) bool {
	if len(b) < 4 || len(b) > media.MaxAU {
		return false
	}
	rest := bytes.TrimLeft(b, "\x00")
	return len(rest) >= 2 && len(b)-len(rest) >= 2 && rest[0] == 1
}

// EncodeAU2 copies a stripped access unit into one complete mobile kind-31
// packet. The M1 payload starts with identity, unlike the desktop Qt prefix.
// Neither the proof nor local monotonic clocks cross the native boundary.
func EncodeAU2(au media.AccessUnit) ([]byte, error) {
	if !au.ID.Valid() || !annexB(au.Data) {
		return nil, errors.New("viewerwire: invalid access unit")
	}
	p := make([]byte, HeaderSize+AU2HeaderSize+len(au.Data))
	le := binary.LittleEndian
	le.PutUint32(p, uint32(len(p)-HeaderSize))
	le.PutUint16(p[4:], uint16(KindVideoAU2))
	b := p[HeaderSize:]
	le.PutUint64(b, au.ID.Epoch)
	le.PutUint32(b[8:], au.ID.ConfigID)
	if au.Tagged {
		b[12] |= flagTagged
	}
	if au.Keyframe {
		b[12] |= flagIDR
	}
	le.PutUint64(b[16:], au.ID.Seq)
	le.PutUint32(b[24:], au.RawRTP90k)
	// [28:32] reserved, zero
	le.PutUint64(b[32:], uint64(au.ReceivedNS))
	le.PutUint64(b[40:], uint64(au.CaptureNS))
	copy(b[AU2HeaderSize:], au.Data)
	return p, nil
}

// DecodeAU2 accepts exactly one complete mobile packet. Returned Data
// borrows the packet's storage, valid until the caller reuses the packet.
func DecodeAU2(packet []byte) (media.AccessUnit, error) {
	h, err := ReadHeader(bytes.NewReader(packet), CoreToViewer, Capabilities{Version: 2})
	if err != nil || h.Kind != KindVideoAU2 || int(h.PayloadLen) != len(packet)-HeaderSize {
		return media.AccessUnit{}, errors.New("viewerwire: invalid AU2 framing")
	}
	b := packet[HeaderSize:]
	le := binary.LittleEndian
	flags := le.Uint32(b[12:])
	au := media.AccessUnit{
		ID:     media.AUIdentity{Epoch: le.Uint64(b), ConfigID: le.Uint32(b[8:]), Seq: le.Uint64(b[16:])},
		Tagged: flags&flagTagged != 0, Keyframe: flags&flagIDR != 0,
		RawRTP90k:  le.Uint32(b[24:]),
		ReceivedNS: int64(le.Uint64(b[32:])),
		CaptureNS:  int64(le.Uint64(b[40:])),
		Data:       b[AU2HeaderSize:],
	}
	if le.Uint32(b[28:]) != 0 || flags & ^uint32(flagTagged|flagIDR) != 0 || !au.ID.Valid() || !annexB(au.Data) {
		return media.AccessUnit{}, errors.New("viewerwire: invalid AU2 payload")
	}
	return au, nil
}
