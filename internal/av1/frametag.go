package av1

import (
	"bytes"
	"encoding/binary"
	"errors"
)

const (
	metadataT35    = 4
	countryUSA     = 0xb5
	tagPayloadSize = 1 + 1 + 16 + 8 + 8 + 16 + 1
	tagSize        = 2 + tagPayloadSize // header, single-byte size, payload
)

var errFrameTag = errors.New("av1: invalid frame receipt")

// AttachFrameTag inserts a T.35 metadata OBU immediately before the frame.
func AttachFrameTag(tu []byte, uuid [16]byte, epoch, serial uint64, proof [16]byte) ([]byte, error) {
	if len(tu) > MaxAU-tagSize {
		return nil, ErrResourceLimit
	}
	u, err := scan(tu, nil)
	if err != nil {
		return nil, err
	}
	if u.count == maxOBUs {
		return nil, ErrResourceLimit
	}
	out := make([]byte, 0, len(tu)+tagSize)
	out = append(out, tu[:u.frameAt]...)
	out = append(out, obuMetadata<<3|2, tagPayloadSize, metadataT35, countryUSA)
	out = append(out, uuid[:]...)
	out = binary.BigEndian.AppendUint64(out, epoch)
	out = binary.BigEndian.AppendUint64(out, serial)
	out = append(out, proof[:]...)
	out = append(out, 0x80)
	return append(out, tu[u.frameAt:]...), nil
}

// ExtractFrameTag strips only matching T.35 messages. Compare the UUID at
// metadata boundaries so even untagged frames with large tiles need no search
// through the compressed pixels. Allocate only on the first actual match.
func ExtractFrameTag(tu []byte, uuid [16]byte) (clean []byte, epoch, serial uint64, proof [16]byte, found bool, err error) {
	copied := 0
	_, err = scan(tu, func(start, end int, data []byte) error {
		if len(data) == 0 || data[0] != countryUSA || !bytes.HasPrefix(data[1:], uuid[:]) {
			return nil
		}
		if len(data) != tagPayloadSize-1 || data[len(data)-1] != 0x80 {
			return errFrameTag
		}
		e := binary.BigEndian.Uint64(data[17:])
		s := binary.BigEndian.Uint64(data[25:])
		p := [16]byte(data[33:])
		if found && (e != epoch || s != serial || p != proof) {
			return errFrameTag
		}
		if !found {
			clean = make([]byte, 0, len(tu)-(end-start))
		}
		clean = append(clean, tu[copied:start]...)
		copied = end
		epoch, serial, proof, found = e, s, p, true
		return nil
	})
	if err != nil {
		return nil, 0, 0, [16]byte{}, false, err
	}
	if !found {
		return tu, 0, 0, [16]byte{}, false, nil
	}
	return append(clean, tu[copied:]...), epoch, serial, proof, true, nil
}
