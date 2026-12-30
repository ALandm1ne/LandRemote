package transfer

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	ChannelLabel          = "landremote-transfer-v1"
	ChunkPayloadSize      = 12 * 1024
	MaxWireMessageBytes   = 14 * 1024
	DefaultHighWaterBytes = 256 * 1024
	DefaultLowWaterBytes  = 64 * 1024
	MaxFilesPerOffer      = 256
	maxOfferBytes         = 512 * 1024
)

type TargetKind string

const (
	Downloads  TargetKind = "downloads"
	Drop       TargetKind = "drop"
	Explicit   TargetKind = "explicit"
	Clipboard  TargetKind = "clipboard"
	DropTicket TargetKind = "drop_ticket_v1"
)

type OfferFile struct {
	FileID uint32
	Name   string
	Size   int64
}

type Offer struct {
	TransferID   uint64
	Files        []OfferFile
	TargetKind   TargetKind
	DropX, DropY int32
	HasDropPoint bool
	DestDir      string
}

type Accept struct {
	TransferID  uint64
	ResolvedDir string
}

type Reject struct {
	TransferID uint64
	Reason     string
}

type Cancel struct {
	TransferID uint64
	Reason     string
}

type FileDone struct {
	TransferID uint64
	FileID     uint32
	Size       int64
	SHA256     string
}

type FileAck struct {
	TransferID           uint64
	FileID               uint32
	SavedName, SavedPath string
	OK                   bool
	Error                string
}

type Complete struct {
	TransferID uint64
	OK         bool
	Error      string
}

func (o Offer) Validate() error {
	if o.TransferID == 0 || len(o.Files) == 0 || len(o.Files) > MaxFilesPerOffer {
		return errors.New("invalid transfer ID or file count")
	}
	switch o.TargetKind {
	case Downloads, Clipboard, Drop, Explicit:
	case DropTicket:
		// Ticket v1 is viewer to host only. Its opaque transfer ID is the
		// entire destination. No path or stale coordinate may override it.
		if o.TransferID&1 == 0 || o.TransferID>>63 != 0 || o.DropX != 0 || o.DropY != 0 {
			return errors.New("invalid drop ticket")
		}
	default:
		return errors.New("unknown target kind")
	}
	if (o.TargetKind == Explicit) != (o.DestDir != "") || (o.HasDropPoint && o.TargetKind != Drop) || len(o.DestDir) > 4096 || !utf8.ValidString(o.DestDir) {
		return errors.New("invalid transfer destination")
	}
	var total int64
	seen := make(map[uint32]bool)
	var names map[string]bool
	if o.TargetKind == DropTicket {
		names = make(map[string]bool, len(o.Files))
	}
	for i, f := range o.Files {
		if err := ValidateFileName(f.Name); err != nil {
			return err
		}
		if seen[f.FileID] || f.Size < 0 || f.Size > math.MaxInt64-total {
			return errors.New("invalid file ID or size")
		}
		seen[f.FileID] = true
		total += f.Size
		if o.TargetKind == DropTicket {
			name := strings.ToUpper(f.Name)
			if f.FileID != uint32(i+1) || names[name] || total > 1<<40 {
				return errors.New("invalid drop file group")
			}
			names[name] = true
		}
	}
	return nil
}

// Frames start with version, type, and a big-endian session-unique transfer ID.
// Offer pages add total bytes and byte offset. Data adds file ID and byte offset.
type FrameType byte

const (
	OfferPage FrameType = iota + 1
	Accepted
	Rejected
	Cancelled
	Data
	Done
	Ack
	Completed
)

const header = 10

var malformed = errors.New("invalid transfer frame")

func Inspect(b []byte) (FrameType, uint64, error) {
	if len(b) < header || len(b) > MaxWireMessageBytes || b[0] != 1 || b[1] < byte(OfferPage) || b[1] > byte(Completed) {
		return 0, 0, malformed
	}
	id := binary.BigEndian.Uint64(b[2:])
	if id == 0 {
		return 0, 0, malformed
	}
	return FrameType(b[1]), id, nil
}

func frame(k FrameType, id uint64, n int) []byte {
	b := make([]byte, header+n)
	b[0] = 1
	b[1] = byte(k)
	binary.BigEndian.PutUint64(b[2:], id)
	return b
}

func encodeControl(k FrameType, id uint64, v any) ([]byte, error) {
	p, e := json.Marshal(v)
	if e != nil {
		return nil, e
	}
	if len(p) > ChunkPayloadSize {
		return nil, malformed
	}
	b := frame(k, id, len(p))
	copy(b[header:], p)
	return b, nil
}

func decodeControl(b []byte, id uint64, v any, bodyID *uint64) error {
	if len(b)-header > ChunkPayloadSize || json.Unmarshal(b[header:], v) != nil || *bodyID != id {
		return malformed
	}
	return nil
}

func offerFrames(o Offer) ([][]byte, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	p, e := json.Marshal(o)
	if e != nil {
		return nil, e
	}
	if len(p) > maxOfferBytes {
		return nil, malformed
	}
	var frames [][]byte
	for off := 0; off < len(p); off += ChunkPayloadSize {
		n := min(ChunkPayloadSize, len(p)-off)
		b := frame(OfferPage, o.TransferID, 8+n)
		binary.BigEndian.PutUint32(b[header:], uint32(len(p)))
		binary.BigEndian.PutUint32(b[header+4:], uint32(off))
		copy(b[header+8:], p[off:off+n])
		frames = append(frames, b)
	}
	return frames, nil
}

func chunk(id uint64, file uint32, off int64, p []byte) []byte {
	b := frame(Data, id, 12+len(p))
	binary.BigEndian.PutUint32(b[header:], file)
	binary.BigEndian.PutUint64(b[header+4:], uint64(off))
	copy(b[header+12:], p)
	return b
}

type Transport interface {
	Send([]byte) error
	BufferedAmount() uint64
	OnBufferedAmountLow(threshold uint64, notify func())
}

func sendControl(t Transport, k FrameType, id uint64, v any) error {
	b, e := encodeControl(k, id, v)
	if e != nil {
		return e
	}
	return t.Send(b)
}

func remoteError(s string) error { return fmt.Errorf("peer terminated transfer: %s", s) }
