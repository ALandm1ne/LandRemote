package clipboardwire

import (
	"bytes"
	"encoding/binary"
	"unicode/utf8"
)

const (
	Version2        = 2
	MaxPNGBytesV2   = 32 << 20
	MaxControlBytes = 512
	HeaderSize      = 44
)

type Format uint8

const (
	FormatUTF8 Format = 1 << iota
	FormatPNG
)

type Opcode uint8

const (
	OpOffer Opcode = iota + 1
	OpRequest
	OpBegin
	OpChunk
	OpComplete
	OpCancel
	OpError
)

type Code uint8

const (
	CodeStale Code = iota + 1
	CodeUnsupported
	CodeTooLarge
	CodeDenied
	CodeTimeout
	CodeInvalid
	CodeBusy
)

// Ref identifies a copy within a session generation. Zero IDs are reserved.
type Ref struct {
	Origin               [16]byte
	UpdateID, Generation uint64
}

// Message is a v2 frame. Only Offer can advertise multiple formats.
// RequestID is zero on Offer and nonzero throughout a request, including its ACK.
type Message struct {
	Ref
	Opcode          Opcode
	Format          Format
	Flags           uint8
	RequestID       uint64
	TextLen, PNGLen uint32
	Total           uint32
	SHA256          [32]byte
	Offset          uint32
	Data            []byte
	Code            Code
}

func (f Format) limit() uint32 {
	switch f {
	case FormatUTF8:
		return MaxTextBytes
	case FormatPNG:
		return MaxPNGBytesV2
	}
	return 0
}

func ValidateData(f Format, data []byte) error {
	switch f {
	case FormatUTF8:
		if len(data) <= MaxTextBytes && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
			return nil
		}
	case FormatPNG:
		return ValidatePNG(data)
	}
	return invalid
}

// Validate rejects unused fields as well as malformed wire values.
func (m Message) Validate() error {
	if m.Flags != 0 || m.Origin == ([16]byte{}) || m.UpdateID == 0 || m.Generation == 0 {
		return invalid
	}
	if m.Opcode != OpOffer && (m.RequestID == 0 || m.Format.limit() == 0 || m.TextLen != 0 || m.PNGLen != 0) {
		return invalid
	}
	if m.Opcode != OpBegin && (m.Total != 0 || m.SHA256 != ([32]byte{})) {
		return invalid
	}
	if m.Opcode != OpChunk && (m.Offset != 0 || len(m.Data) != 0) {
		return invalid
	}
	if m.Opcode != OpCancel && m.Opcode != OpError && m.Code != 0 {
		return invalid
	}
	switch m.Opcode {
	case OpOffer:
		if m.RequestID != 0 || m.Format == 0 || m.Format&^(FormatUTF8|FormatPNG) != 0 ||
			m.TextLen > MaxTextBytes || (m.Format&FormatUTF8 == 0 && m.TextLen != 0) ||
			m.PNGLen > MaxPNGBytesV2 || (m.Format&FormatPNG != 0) != (m.PNGLen != 0) {
			return invalid
		}
	case OpRequest, OpComplete:
	case OpBegin:
		if m.Total > m.Format.limit() || (m.Format == FormatPNG && m.Total == 0) {
			return invalid
		}
	case OpChunk:
		if len(m.Data) == 0 || len(m.Data) > MaxChunkPayload || uint64(m.Offset)+uint64(len(m.Data)) > uint64(m.Format.limit()) {
			return invalid
		}
	case OpCancel, OpError:
		if m.Code < CodeStale || m.Code > CodeBusy {
			return invalid
		}
	default:
		return invalid
	}
	return nil
}

func EncodeV2(m Message) ([]byte, error) { return encodeInto(nil, m) }

func encodeInto(buf []byte, m Message) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	n := HeaderSize
	switch m.Opcode {
	case OpOffer:
		n += 8
	case OpBegin:
		n += 36
	case OpChunk:
		n += 4 + len(m.Data)
	case OpCancel, OpError:
		n++
	}
	if cap(buf) < n {
		buf = make([]byte, n)
	}
	b := buf[:n]
	b[0], b[1], b[2], b[3] = Version2, byte(m.Opcode), byte(m.Format), 0
	copy(b[4:20], m.Origin[:])
	be := binary.BigEndian
	be.PutUint64(b[20:], m.UpdateID)
	be.PutUint64(b[28:], m.Generation)
	be.PutUint64(b[36:], m.RequestID)
	p := b[HeaderSize:]
	switch m.Opcode {
	case OpOffer:
		be.PutUint32(p, m.TextLen)
		be.PutUint32(p[4:], m.PNGLen)
	case OpBegin:
		be.PutUint32(p, m.Total)
		copy(p[4:], m.SHA256[:])
	case OpChunk:
		be.PutUint32(p, m.Offset)
		copy(p[4:], m.Data)
	case OpCancel, OpError:
		p[0] = byte(m.Code)
	}
	return b, nil
}

// DecodeV2 borrows Chunk.Data from b until the caller consumes the frame.
func DecodeV2(b []byte) (Message, error) {
	if len(b) < HeaderSize || len(b) > MaxWireMessageBytes || b[0] != Version2 || (Opcode(b[1]) != OpChunk && len(b) > MaxControlBytes) {
		return Message{}, invalid
	}
	be := binary.BigEndian
	m := Message{Opcode: Opcode(b[1]), Format: Format(b[2]), Flags: b[3], RequestID: be.Uint64(b[36:])}
	m.Ref = Ref{[16]byte(b[4:20]), be.Uint64(b[20:]), be.Uint64(b[28:])}
	p := b[HeaderSize:]
	switch m.Opcode {
	case OpOffer:
		if len(p) != 8 {
			return Message{}, invalid
		}
		m.TextLen, m.PNGLen = be.Uint32(p), be.Uint32(p[4:])
	case OpRequest, OpComplete:
		if len(p) != 0 {
			return Message{}, invalid
		}
	case OpBegin:
		if len(p) != 36 {
			return Message{}, invalid
		}
		m.Total, m.SHA256 = be.Uint32(p), [32]byte(p[4:])
	case OpChunk:
		if len(p) < 5 {
			return Message{}, invalid
		}
		m.Offset, m.Data = be.Uint32(p), p[4:len(p):len(p)]
	case OpCancel, OpError:
		if len(p) != 1 {
			return Message{}, invalid
		}
		m.Code = Code(p[0])
	default:
		return Message{}, invalid
	}
	if err := m.Validate(); err != nil {
		return Message{}, err
	}
	return m, nil
}
