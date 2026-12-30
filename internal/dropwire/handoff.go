package dropwire

import (
	"encoding/binary"
	"strings"

	"landremote/internal/clipboardwire"
	"landremote/internal/transfer"
)

const (
	FilesAllowed = 1 << iota
	DirectoryDropAllowed
	VirtualDropAllowed
	OrdinaryDesktop
)

const (
	RouteDirectory  = 1
	RouteVirtualOLE = 2
	EffectCopy      = 1
	ClaimTimeoutMS  = 15_000
)

type Policy struct {
	GrantRevision, PolicyRevision uint64
	Capabilities                  uint32
}

func (p Policy) Validate() error {
	if p.GrantRevision == 0 || p.PolicyRevision == 0 ||
		p.Capabilities & ^uint32(FilesAllowed|DirectoryDropAllowed|VirtualDropAllowed|OrdinaryDesktop) != 0 {
		return ErrInvalidFrame
	}
	return nil
}

func (p Policy) routes() uint8 {
	if p.Capabilities&(FilesAllowed|OrdinaryDesktop) != FilesAllowed|OrdinaryDesktop {
		return 0
	}
	return uint8((p.Capabilities & (DirectoryDropAllowed | VirtualDropAllowed)) >> 1)
}

type Prepare struct {
	SourceGrant, TargetGrant                  uint64
	SourceID, GeometryRevision, CaptureSerial uint64
	TransferID                                uint64
	X, Y                                      int32
	EntryCount                                uint16
	AllowedRoutes, AllowedEffects             uint8
	TotalBytes                                uint64
	OfferRef                                  clipboardwire.Ref
	MetadataSHA256                            [32]byte
}

func (p Prepare) Identity(epoch uint64) CaptureIdentity {
	return CaptureIdentity{epoch, p.SourceID, p.GeometryRevision, p.CaptureSerial}
}

func validTransferID(id uint64) bool {
	// Viewer initiated, outside the clipboard staging namespace.
	return id&1 == 1 && id < 1<<63
}

func validRef(ref clipboardwire.Ref) bool {
	return ref.Origin != [16]byte{} && ref.UpdateID != 0 && ref.Generation != 0
}

func (p Prepare) Validate() error {
	if p.SourceGrant == 0 || p.TargetGrant == 0 || p.SourceID == 0 || p.GeometryRevision == 0 || p.CaptureSerial == 0 ||
		!validTransferID(p.TransferID) || p.X < 0 || p.Y < 0 ||
		p.EntryCount == 0 || p.EntryCount > clipboardwire.MaxFileEntries ||
		p.AllowedRoutes == 0 || p.AllowedRoutes & ^uint8(RouteDirectory|RouteVirtualOLE) != 0 ||
		p.AllowedEffects != EffectCopy || p.TotalBytes > uint64(clipboardwire.MaxFileBytes) ||
		!validRef(p.OfferRef) || p.MetadataSHA256 == [32]byte{} {
		return ErrInvalidFrame
	}
	return nil
}

// OfferFrame is one complete v2 FileOffer frame. Its metadata may end in the
// middle of a UTF-8 character. FileOfferAssembler validates the whole group.
type OfferFrame []byte

const (
	digestOffset   = clipboardwire.HeaderSize + 8
	metadataOffset = digestOffset + 32
)

func (b OfferFrame) Validate() error {
	if len(b) <= metadataOffset || len(b) > metadataOffset+clipboardwire.MaxChunkPayload ||
		b[0] != clipboardwire.Version2 || b[1] != byte(clipboardwire.OpFileOffer) ||
		b[2] != 0 || b[3] != 0 || binary.BigEndian.Uint64(b[36:]) != 0 {
		return ErrInvalidFrame
	}
	var ref clipboardwire.Ref
	if _, err := binary.Decode(b[4:], binary.BigEndian, &ref); err != nil || !validRef(ref) {
		return ErrInvalidFrame
	}
	v := b[clipboardwire.HeaderSize:]
	total, offset := binary.BigEndian.Uint32(v), binary.BigEndian.Uint32(v[4:])
	if offset >= total || offset%clipboardwire.MaxChunkPayload != 0 ||
		len(b)-metadataOffset != int(min(total-offset, clipboardwire.MaxChunkPayload)) {
		return ErrInvalidFrame
	}
	return nil
}

// MetadataHash uses the v2 encoder's digest of the entire metadata, excluding
// frame headers, offsets and fragment boundaries.
func MetadataHash(offer clipboardwire.FileOffer) ([32]byte, error) {
	if offer.Format != 0 || offer.TextLen != 0 || offer.PNGLen != 0 {
		return [32]byte{}, ErrInvalidFrame
	}
	frames, err := clipboardwire.EncodeFileOffer(offer)
	if err != nil {
		return [32]byte{}, err
	}
	return [32]byte(frames[0][digestOffset:metadataOffset]), nil
}

// BindOffer fills the four metadata fields atomically. Set the allowed routes
// first so a long virtual filename cannot be truncated for disk delivery.
func (p *Prepare) BindOffer(offer clipboardwire.FileOffer) error {
	digest, err := MetadataHash(offer)
	if err != nil {
		return err
	}
	bound := *p
	bound.OfferRef, bound.MetadataSHA256 = offer.OfferID, digest
	bound.EntryCount, bound.TotalBytes = uint16(len(offer.Entries)), 0
	for _, e := range offer.Entries {
		if e.Attributes&clipboardwire.FileAttributeDirectory != 0 || strings.Contains(e.Name, "/") ||
			(p.AllowedRoutes&RouteDirectory != 0 && transfer.ValidateFileName(e.Name) != nil) {
			return ErrInvalidFrame
		}
		// The v2 encoder already checked each size and the aggregate 1 TiB limit.
		bound.TotalBytes += uint64(e.Size)
	}
	if err := bound.Validate(); err != nil {
		return err
	}
	*p = bound
	return nil
}

func (p Prepare) ValidateOffer(offer clipboardwire.FileOffer) error {
	bound := p
	if err := bound.BindOffer(offer); err != nil {
		return err
	}
	if bound != p {
		return ErrInvalidFrame
	}
	return nil
}

type Ready struct {
	SourceGrant, TargetGrant, TransferID uint64
	Route, Effect                        uint8
}

func (r Ready) Validate() error {
	if r.SourceGrant == 0 || r.TargetGrant == 0 || !validTransferID(r.TransferID) ||
		(r.Route != RouteDirectory && r.Route != RouteVirtualOLE) || r.Effect != EffectCopy {
		return ErrInvalidFrame
	}
	return nil
}

type Commit Ready

func (c Commit) Validate() error { return Ready(c).Validate() }

// DiskRoute is a receipt for a receiver-local directory reservation. It must
// never disclose a directory name, login identity or handle.
type DiskRoute struct {
	TransferID, TargetGrant uint64
	ClaimTimeoutMS          uint32
}

func (v DiskRoute) Validate() error {
	if !validTransferID(v.TransferID) || v.TargetGrant == 0 || v.ClaimTimeoutMS != ClaimTimeoutMS {
		return ErrInvalidFrame
	}
	return nil
}

type ContentOpen struct {
	TargetGrant, ExtractionGeneration uint64
}

func (v ContentOpen) Validate() error {
	if v.TargetGrant == 0 || v.ExtractionGeneration == 0 {
		return ErrInvalidFrame
	}
	return nil
}

type Cancel struct {
	Reason uint16
}

func (v Cancel) Validate() error {
	if v.Reason > ReasonDesktopChanged {
		return ErrInvalidFrame
	}
	return nil
}
