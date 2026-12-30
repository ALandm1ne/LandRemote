package clipboardwire

import (
	"context"
	"encoding/binary"
	"errors"
	"time"
)

// Lazy file pull requires explicit capability negotiation in session signaling.
// Never send file opcodes to a peer that only advertised Version2.
// DecodeV2 retains its original, closed set of text/image opcodes.
const (
	OpFileOffer Opcode = 0x10 + iota
	OpFilePull
	OpFileResp
	OpFileChunk
	OpFileCancel

	MaxFileRequests    = 4
	MaxFileOfferTTL    = 30 * time.Minute
	FileRequestTimeout = 10 * time.Second
)

// IsFileFrame classifies the envelope only. The endpoint still validates
// the complete offer or range frame before granting access.
func IsFileFrame(b []byte) bool {
	return len(b) >= 2 && b[0] == Version2 && Opcode(b[1]) >= OpFileOffer && Opcode(b[1]) <= OpFileRevoke
}

var (
	ErrFileBusy  = errors.New("clipboard file request limit reached")
	ErrFileStale = errors.New("clipboard file offer expired or superseded")
)

// FileCapabilities can accompany the existing clipboard version in signaling.
// An omitted capability, including in a legacy agent, defaults to false.
type FileCapabilities struct {
	Version    uint8
	LazyFiles  bool
	FileRevoke bool
}

// FilePolicy is the effective grant after checking both endpoints. Unknown,
// switching and secure desktops must all leave OrdinaryDesktop false.
type FilePolicy struct {
	ClipboardEnabled, FilesEnabled, OrdinaryDesktop bool
}

type FileNegotiation struct {
	Allowed          bool
	FallbackToSlice3 bool
	FileRevoke       bool
}

// FallbackToSlice3 selects a protocol only. A denied grant must never
// publish, stage, or transfer via either protocol.
func NegotiateFiles(local, peer FileCapabilities, policy FilePolicy) FileNegotiation {
	allowed := policy.ClipboardEnabled && policy.FilesEnabled && policy.OrdinaryDesktop
	lazy := allowed && local.Version == Version2 && peer.Version == Version2 && local.LazyFiles && peer.LazyFiles
	return FileNegotiation{Allowed: allowed, FallbackToSlice3: !lazy, FileRevoke: lazy && local.FileRevoke && peer.FileRevoke}
}

func isValidFileRef(id Ref) bool {
	return id.Origin != ([16]byte{}) && id.UpdateID != 0 && id.Generation != 0
}

// File frames use the v2 envelope with reserved format and flags bytes.
func appendFileHeader(buf []byte, op Opcode, id Ref, requestID uint64) []byte {
	buf = append(buf, Version2, byte(op), 0, 0)
	buf = append(buf, id.Origin[:]...)
	be := binary.BigEndian
	buf = be.AppendUint64(buf, id.UpdateID)
	buf = be.AppendUint64(buf, id.Generation)
	return be.AppendUint64(buf, requestID)
}

func parseFileHeader(b []byte) (Opcode, Ref, uint64, []byte, error) {
	if len(b) < HeaderSize || len(b) > MaxWireMessageBytes || b[0] != Version2 || b[2] != 0 || b[3] != 0 {
		return 0, Ref{}, 0, nil, invalid
	}
	be := binary.BigEndian
	id := Ref{Origin: [16]byte(b[4:20]), UpdateID: be.Uint64(b[20:]), Generation: be.Uint64(b[28:])}
	if !isValidFileRef(id) {
		return 0, Ref{}, 0, nil, invalid
	}
	return Opcode(b[1]), id, be.Uint64(b[36:]), b[HeaderSize:], nil
}

// FileLifetime belongs to one authenticated origin. Serialize Replace and
// Revoke with the corresponding offer swap. Keep the high-water mark even
// after expiry, so an ordered replay cannot renew an old lease.
type FileLifetime struct {
	last   Ref
	revoke context.CancelFunc
}

func (l *FileLifetime) Replace(parent context.Context, id Ref, ttl time.Duration) (context.Context, error) {
	if !isValidFileRef(id) || ttl <= 0 || ttl > MaxFileOfferTTL {
		return nil, invalid
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if old := l.last; old != (Ref{}) && (id.Origin != old.Origin || id.Generation < old.Generation ||
		id.Generation == old.Generation && id.UpdateID <= old.UpdateID) {
		return nil, ErrFileStale
	}
	l.Revoke()
	ctx, cancel := context.WithTimeout(parent, ttl)
	l.last, l.revoke = id, cancel
	return ctx, nil
}

func (l *FileLifetime) Revoke() {
	if l.revoke != nil {
		l.revoke()
		l.revoke = nil
	}
}
