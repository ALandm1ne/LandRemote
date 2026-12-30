// Package dropwire implements the bounded, ordered landremote-drop-v1
// channel. It carries file metadata and range frames from clipboardwire but
// has an independent epoch, operation namespace and authorization policy.
package dropwire

import (
	"encoding/binary"
	"errors"

	"landremote/internal/clipboardwire"
)

const (
	DropChannelLabel = "landremote-drop-v1"
	Version          = 1
	HeaderSize       = 32
	MaxBodyBytes     = 14336
	MaxFrameBytes    = HeaderSize + MaxBodyBytes
)

const (
	OpGeometry = 0x01 + iota
	OpGeometryInvalidate
	OpPolicy
)
const (
	OpPrepare = 0x10 + iota
	OpOfferFrame
	OpReady
	OpCommit
	OpRangeFrame
	OpResult
	OpCancel
	OpDiskRoute
	OpExtractDone
	OpContentOpen
)

var ErrInvalidFrame = errors.New("invalid drop frame")

type Header struct {
	Version, Opcode            uint8
	Flags                      uint16
	BodyLen                    uint32
	Epoch, Operation, Sequence uint64
}

type Body interface {
	Validate() error
}

// Each fixed body is a packed, big-endian value followed by zero or more
// reserved bytes. The size on the wire is independent of native alignment.
var fixedSize = [...]uint32{
	OpGeometry: 68, OpGeometryInvalidate: 24, OpPolicy: 24,
	OpPrepare: 132, OpReady: 32, OpCommit: 32, OpResult: 32,
	OpCancel: 8, OpDiskRoute: 24, OpExtractDone: 32, OpContentOpen: 16,
}

func (h Header) Validate() error {
	if h.Version != Version || h.Flags != 0 || h.Epoch == 0 || h.Sequence == 0 ||
		h.BodyLen == 0 || h.BodyLen > MaxBodyBytes ||
		(h.Operation == 0) != (h.Opcode <= OpPolicy) || (h.Operation != 0 && h.Operation&1 == 0) {
		return ErrInvalidFrame
	}
	switch h.Opcode {
	case OpOfferFrame:
		if h.BodyLen < 85 || h.BodyLen > 12372 {
			return ErrInvalidFrame
		}
	case OpRangeFrame:
		if h.BodyLen < 60 || h.BodyLen > 12352 {
			return ErrInvalidFrame
		}
	default:
		if int(h.Opcode) >= len(fixedSize) || h.BodyLen != fixedSize[h.Opcode] {
			return ErrInvalidFrame
		}
	}
	return nil
}

func fixedOpcode(body Body) uint8 {
	switch body.(type) {
	case Geometry:
		return OpGeometry
	case GeometryInvalidate:
		return OpGeometryInvalidate
	case Policy:
		return OpPolicy
	case Prepare:
		return OpPrepare
	case Ready:
		return OpReady
	case Commit:
		return OpCommit
	case Result:
		return OpResult
	case Cancel:
		return OpCancel
	case DiskRoute:
		return OpDiskRoute
	case ExtractDone:
		return OpExtractDone
	case ContentOpen:
		return OpContentOpen
	}
	return 0
}

// Encode accepts concrete values, including clipboardwire's four FileFrame
// types for ranges. Only the transport writer should allocate sequence IDs.
func Encode(epoch, operation, sequence uint64, body Body) ([]byte, error) {
	h := Header{Version: Version, Epoch: epoch, Operation: operation, Sequence: sequence}
	var data []byte
	switch v := body.(type) {
	case OfferFrame:
		if err := v.Validate(); err != nil {
			return nil, err
		}
		h.Opcode, h.BodyLen, data = OpOfferFrame, uint32(len(v)), v
	case clipboardwire.FileFrame:
		b, err := clipboardwire.EncodeFileFrame(v)
		if err != nil {
			return nil, ErrInvalidFrame
		}
		h.Opcode, h.BodyLen, data = OpRangeFrame, uint32(len(b)), b
	default:
		h.Opcode = fixedOpcode(body)
		if h.Opcode == 0 || body.Validate() != nil {
			return nil, ErrInvalidFrame
		}
		h.BodyLen = fixedSize[h.Opcode]
	}
	if err := h.Validate(); err != nil {
		return nil, err
	}
	b := make([]byte, HeaderSize+h.BodyLen)
	if _, err := binary.Encode(b, binary.BigEndian, h); err != nil {
		return nil, err
	}
	if data != nil {
		copy(b[HeaderSize:], data)
	} else if _, err := binary.Encode(b[HeaderSize:], binary.BigEndian, body); err != nil {
		return nil, err
	}
	return b, nil
}

func decodeFixed[T Body](p []byte) (Body, error) {
	var body T
	n, err := binary.Decode(p, binary.BigEndian, &body)
	if err != nil || body.Validate() != nil {
		return nil, ErrInvalidFrame
	}
	for _, b := range p[n:] {
		if b != 0 {
			return nil, ErrInvalidFrame
		}
	}
	return body, nil
}

func decodeBody(op uint8, p []byte) (Body, error) {
	switch op {
	case OpGeometry:
		return decodeFixed[Geometry](p)
	case OpGeometryInvalidate:
		return decodeFixed[GeometryInvalidate](p)
	case OpPolicy:
		return decodeFixed[Policy](p)
	case OpPrepare:
		return decodeFixed[Prepare](p)
	case OpOfferFrame:
		b := OfferFrame(p)
		return b, b.Validate()
	case OpReady:
		return decodeFixed[Ready](p)
	case OpCommit:
		return decodeFixed[Commit](p)
	case OpRangeFrame:
		return clipboardwire.DecodeFileFrame(p)
	case OpResult:
		return decodeFixed[Result](p)
	case OpCancel:
		return decodeFixed[Cancel](p)
	case OpDiskRoute:
		return decodeFixed[DiskRoute](p)
	case OpExtractDone:
		return decodeFixed[ExtractDone](p)
	case OpContentOpen:
		return decodeFixed[ContentOpen](p)
	}
	return nil, ErrInvalidFrame
}

// Decode validates a single frame. OfferFrame and FileContentPullChunk borrow
// the input bytes. Use Session for sequence, authorization and state checks.
func Decode(b []byte) (Header, Body, error) {
	var h Header
	if len(b) < HeaderSize || len(b) > MaxFrameBytes {
		return Header{}, nil, ErrInvalidFrame
	}
	if _, err := binary.Decode(b, binary.BigEndian, &h); err != nil ||
		h.Validate() != nil || len(b) != HeaderSize+int(h.BodyLen) {
		return Header{}, nil, ErrInvalidFrame
	}
	body, err := decodeBody(h.Opcode, b[HeaderSize:len(b):len(b)])
	if err != nil {
		return Header{}, nil, ErrInvalidFrame
	}
	return h, body, nil
}
