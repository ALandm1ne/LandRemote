package clipboardwire

import (
	"encoding/binary"

	diag "landremote/internal/interactiondiag"
)

// FileRevoke is negotiated independently from LazyFiles. RequestID is zero:
// it retires a whole descriptor group, never an individual range.
const OpFileRevoke Opcode = 0x15

type RevokeReason uint8

const (
	RevokeReplaced RevokeReason = iota + 1
	RevokeSourceChanged
	RevokePolicy
	RevokeDesktop
	RevokeExpired
	RevokeDisconnected
	RevokeAgentExit
	RevokeProtocol
	RevokeUnverifiable
)

type FileRevoke struct {
	OfferID Ref
	Reason  RevokeReason
}

func (v FileRevoke) Validate() error {
	if !isValidFileRef(v.OfferID) || v.Reason < RevokeReplaced || v.Reason > RevokeUnverifiable {
		return invalid
	}
	return nil
}
func EncodeFileRevoke(v FileRevoke) ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	return append(appendFileHeader(nil, OpFileRevoke, v.OfferID, 0), byte(v.Reason)), nil
}
func DecodeFileRevoke(b []byte) (FileRevoke, error) {
	op, id, req, p, err := parseFileHeader(b)
	if err != nil || op != OpFileRevoke || req != 0 || len(p) != 1 {
		return FileRevoke{}, invalid
	}
	v := FileRevoke{id, RevokeReason(p[0])}
	if err := v.Validate(); err != nil {
		return FileRevoke{}, err
	}
	return v, nil
}

// One watermark belongs to one authenticated direction. It never rolls
// back on cancellation, expiry or a failed native installation.
type OfferWatermark Ref

func (w *OfferWatermark) Advance(id Ref) error {
	if !isValidFileRef(id) {
		return invalid
	}
	if w.UpdateID != 0 && (id.Origin != w.Origin || id.Generation < w.Generation ||
		id.Generation == w.Generation && id.UpdateID <= w.UpdateID) {
		return ErrFileStale
	}
	*w = OfferWatermark(id)
	return nil
}

// OfferIngress is owned by the ordered receiver. A complete candidate must
// still be checked when claiming it for asynchronous native installation.
type OfferIngress struct {
	Seen                 OfferWatermark
	assembly             FileOfferAssembler
	Candidate, Published Ref
}

func (a *OfferIngress) Push(b []byte) (*FileOffer, error) {
	op, id, req, p, err := parseFileHeader(b)
	if err != nil || op != OpFileOffer || req != 0 || len(p) <= offerChunkPrefix {
		return nil, invalid
	}
	total, off := binary.BigEndian.Uint32(p), binary.BigEndian.Uint32(p[4:])
	if off == 0 {
		if total < offerPrefix+entryPrefix+1 || total > maxFileOfferBytes || len(p)-offerChunkPrefix != min(int(total), MaxChunkPayload) {
			return nil, invalid
		}
		if err := a.Seen.Advance(id); err != nil {
			return nil, err
		}
		a.assembly.Reset()
		a.Candidate = Ref{}
		diag.Record(diag.Event{Stage: diag.OfferFirstFragment, Operation: id.UpdateID, GrantRev: id.Generation})
	} else if id != a.assembly.id {
		return nil, ErrFileStale
	}
	o, err := a.assembly.Push(b)
	if o != nil {
		a.Candidate = id
		diag.Record(diag.Event{Stage: diag.OfferAssembled, Operation: id.UpdateID, GrantRev: id.Generation})
	}
	return o, err
}

func (a *OfferIngress) Commit(id Ref) error {
	if id == (Ref{}) || a.Candidate != id {
		return ErrFileStale
	}
	a.Candidate, a.Published = Ref{}, id
	return nil
}

// Revoke only matches existing work. The session must also cancel the
// matching native lease. Even a valid future Ref cannot advance Seen.
func (a *OfferIngress) Revoke(id Ref) bool {
	if id == (Ref{}) {
		return false
	}
	switch id {
	case a.assembly.id:
		a.assembly.Reset()
	case a.Candidate:
		a.Candidate = Ref{}
	case a.Published:
		a.Published = Ref{}
	default:
		return false
	}
	return true
}
