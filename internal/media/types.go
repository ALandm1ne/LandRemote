// Package media contains platform-independent access units and decoder limits.
package media

import "maps"

const MaxAU = 4 << 20

// AUIdentity is the receipt key, independent of decoder timing and reordering.
type AUIdentity struct {
	Epoch    uint64 `json:"epoch"`
	ConfigID uint32 `json:"config_id"`
	Seq      uint64 `json:"seq"`
}

func (id AUIdentity) Valid() bool { return id.Epoch != 0 && id.ConfigID != 0 && id.Seq != 0 }

type FrameTag struct {
	Epoch, Serial uint64
	Proof         [16]byte `json:"-"`
}

type AccessUnit struct {
	SourceGeometry *SourceGeometry `json:"-"`
	ID             AUIdentity
	Data           []byte // Annex B with the private SEI removed
	RawRTP90k      uint32
	ContinuousPTS  uint64
	ReceivedNS     int64
	CaptureNS      int64
	MonoRecvNS     int64 // local dwell measurement only
	Keyframe       bool
	Tagged         bool
	Tag            FrameTag `json:"-"`
}

type CodecCaps struct {
	NV12, P010, YUV444 bool
}

type DecodeCaps struct {
	Codecs                              map[string]CodecCaps
	MaxWidth, MaxHeight, MaxFPS, MaxDPB uint32
}

func (c DecodeCaps) Clone() DecodeCaps {
	c.Codecs = maps.Clone(c.Codecs)
	return c
}

type PresentAttestationCaps struct {
	ReliableRenderReceipt, SupportsReorderID bool
}
