package transfer

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// Version 2 is opt-in. Negotiate it before routing frames to InspectV2.
// The ten-byte header and chunk layout are shared with v1, but Inspect and
// all v1 endpoints continue to reject every v2 message.
const ChannelLabelV2 = "landremote-transfer-v2"

const (
	ResumeQueryFrame FrameType = 1 + iota
	ResumeOfferFrame
	ResumeProofFrame
	ResumeAcceptFrame
	ResumeChunkFrame
	ResumeDoneFrame
	ResumeResultFrame
	ResumePauseFrame
	ResumeCancelFrame
	ResumeRejectFrame
)

// One transfer ID identifies one file on the ordered channel. Persist the ID,
// file ID and normalized relative path across attempts. All digests are hex.
type ResumeQuery struct {
	TransferID     uint64
	FileID         uint32
	RelativePath   string
	TotalSize      int64
	FinalSHA256    string
	ConflictPolicy ConflictPolicy
}

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (q *ResumeQuery) normalize() error {
	if q.TransferID == 0 || q.TotalSize < 0 || q.ConflictPolicy.Validate() != nil ||
		q.FinalSHA256 != "" && !validDigest(q.FinalSHA256) {
		return malformed
	}
	p, err := ParseManagerPath(q.RelativePath, false)
	if err != nil {
		return err
	}
	q.RelativePath = p.String()
	q.FinalSHA256 = strings.ToLower(q.FinalSHA256)
	return nil
}

// The receiver advertises a verified length, never the local prefix digest.
// The sender must prove that its own source agrees at that exact offset.
type ResumeOffer struct {
	FileID        uint32
	ReceivedBytes int64
	Skipped       bool
}

type ResumeProof struct {
	FileID        uint32
	ReceivedBytes int64
	PrefixSHA256  string
}

type ResumeAccept struct {
	FileID       uint32
	ResumeOffset int64
}

type ResumeChunk struct {
	FileID uint32
	Offset int64
	Data   []byte
}

// ResumeResult acknowledges a verified publication or an explicit skip.
// RelativePath contains the actual name after resolving any collision.
type ResumeResult struct {
	FileID           uint32
	ResumeOffset     int64
	RelativePath     string
	Skipped, Renamed bool
}

// InspectV2 validates framing only. Control payloads are bounded JSON objects,
// chunks carry binary data, and pause, cancel and reject have no body.
func InspectV2(b []byte) (FrameType, uint64, error) {
	if len(b) < header || len(b) > MaxWireMessageBytes || b[0] != 2 {
		return 0, 0, malformed
	}
	id := binary.BigEndian.Uint64(b[2:])
	k := FrameType(b[1])
	if id == 0 || (k < ResumeQueryFrame || k > ResumeRejectFrame) && k != DirRequestFrame && k != DirResponseFrame {
		return 0, 0, malformed
	}
	n := len(b) - header
	switch k {
	case ResumePauseFrame, ResumeCancelFrame, ResumeRejectFrame:
		if n != 0 {
			return 0, 0, malformed
		}
	case ResumeChunkFrame:
		if n <= 12 || n > 12+ChunkPayloadSize {
			return 0, 0, malformed
		}
	default:
		if n == 0 {
			return 0, 0, malformed
		}
	}
	return k, id, nil
}

func encodeV2(k FrameType, id uint64, v any) ([]byte, error) {
	var payload []byte
	if v != nil {
		var err error
		payload, err = json.Marshal(v)
		if err != nil {
			return nil, err
		}
	}
	if len(payload) > MaxWireMessageBytes-header {
		return nil, malformed
	}
	b := frame(k, id, len(payload))
	b[0] = 2
	copy(b[header:], payload)
	if _, _, err := InspectV2(b); err != nil {
		return nil, err
	}
	return b, nil
}

// CancelFrameV2 also allows a controller to cancel a checkpoint before
// the next attempt finishes hashing its source and sends ResumeQuery.
func CancelFrameV2(id uint64) []byte {
	b, _ := encodeV2(ResumeCancelFrame, id, nil)
	return b
}

func decodeV2(b []byte, v any) error {
	if len(b) < header || len(b) > MaxWireMessageBytes {
		return malformed
	}
	return decodeObject(b[header:], v)
}

func decodeObject(data []byte, v any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) {
		return malformed
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return malformed
	}
	return nil
}

func (c ResumeChunk) encode(id uint64) []byte {
	b := chunk(id, c.FileID, c.Offset, c.Data)
	b[0], b[1] = 2, byte(ResumeChunkFrame)
	return b
}

// Called after InspectV2 has checked the payload length.
func decodeResumeChunk(b []byte) ResumeChunk {
	p := b[header:]
	return ResumeChunk{binary.BigEndian.Uint32(p), int64(binary.BigEndian.Uint64(p[4:])), p[12:]}
}
