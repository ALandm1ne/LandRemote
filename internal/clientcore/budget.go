package clientcore

import (
	"errors"
	"sync"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

type DecodeBudget = media.DecodeBudget

// DecodeLimits applies only to H.264 SDR BT.709 NV12. A hardware report
// must positively attest this mode and all its limits. Other layers may
// omit a ceiling, e.g. when a legacy Ready has no video_v2.
type DecodeLimits struct {
	Verified       bool   `json:"verified,omitempty"`
	MaxWidth       uint32 `json:"max_width"`
	MaxHeight      uint32 `json:"max_height"`
	MaxFPS         uint32 `json:"max_fps"`
	MaxAU          uint32 `json:"max_au"`
	MaxProfile     uint32 `json:"max_profile"`
	MaxLevel       uint32 `json:"max_level"`
	MaxDPB         uint32 `json:"max_dpb"`
	MaxRefs        uint32 `json:"max_refs"`
	MaxMemoryBytes uint64 `json:"max_memory_bytes"`
}

var (
	ErrBudget    = errors.New("controller: unverified or insufficient H.264 decode budget")
	ErrDowngrade = errors.New("controller: attested capability disappeared for this pairing")
)

func IntersectBudget(hardware, policy, approved, negotiated DecodeLimits) (DecodeBudget, error) {
	h := hardware
	if !h.Verified || h.MaxWidth == 0 || h.MaxHeight == 0 || h.MaxFPS == 0 || h.MaxAU == 0 || h.MaxProfile == 0 || h.MaxLevel == 0 || h.MaxDPB == 0 || h.MaxRefs == 0 || h.MaxMemoryBytes == 0 {
		return DecodeBudget{}, ErrBudget
	}
	b := media.ProductBudget()
	// A portrait endpoint can describe explicit height limits above the
	// product's short edge. Choose the orientation after intersecting every
	// layer so no per-axis hardware or policy constraint is transposed.
	shortEdge := b.MaxHeight
	b.MaxHeight = b.MaxWidth
	limit := func(dst *uint32, v uint32) {
		if v != 0 {
			*dst = min(*dst, v)
		}
	}
	for _, l := range []DecodeLimits{h, policy, approved, negotiated} {
		limit(&b.MaxWidth, l.MaxWidth)
		limit(&b.MaxHeight, l.MaxHeight)
		limit(&b.MaxFPS, l.MaxFPS)
		limit(&b.MaxAU, l.MaxAU)
		limit(&b.MaxProfile, l.MaxProfile)
		limit(&b.MaxLevel, l.MaxLevel)
		limit(&b.MaxDPB, l.MaxDPB)
		limit(&b.MaxRefs, l.MaxRefs)
		if l.MaxMemoryBytes != 0 {
			b.MaxMemoryBytes = min(b.MaxMemoryBytes, l.MaxMemoryBytes)
		}
	}
	if b.MaxWidth > shortEdge {
		b.MaxHeight = min(b.MaxHeight, shortEdge)
	}
	if b.MaxProfile < 100 || b.MaxLevel < 10 || b.MaxWidth < 2 || b.MaxHeight < 2 {
		return DecodeBudget{}, ErrBudget
	}
	b.MaxRefs = min(b.MaxRefs, b.MaxDPB)
	return b, nil
}

type PairGeneration struct {
	Peer         string
	PairedAt     int64
	RevokedEpoch uint64
}

// CapabilityHistory only records authenticated protocol features. A lower
// user-selected resolution is not evidence of a protocol downgrade.
type CapabilityHistory struct {
	mu   sync.Mutex
	seen map[PairGeneration]Capabilities
}
type Capabilities struct {
	VideoV2, FrameProof, OrdinaryOnly, MobileForeground, TextInput, TextTarget bool
}

// OrdinaryOnly is recorded only after the complete mandatory bundle
// (including geometry and lease) has survived all four signed legs.
func controlCapabilities(s rendezvous.MobileScope) Capabilities {
	return Capabilities{VideoV2: true, FrameProof: true, OrdinaryOnly: s.OrdinaryOnly, MobileForeground: true, TextInput: s.Text, TextTarget: s.Text}
}

func (h *CapabilityHistory) Observe(pair PairGeneration, c Capabilities) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pair.Peer == "" || pair.PairedAt <= 0 {
		return ErrDowngrade
	}
	if h.seen == nil {
		h.seen = make(map[PairGeneration]Capabilities)
	}
	old := h.seen[pair]
	if old.VideoV2 && !c.VideoV2 || old.FrameProof && !c.FrameProof || old.OrdinaryOnly && !c.OrdinaryOnly || old.MobileForeground && !c.MobileForeground || old.TextInput && !c.TextInput || old.TextTarget && !c.TextTarget {
		return ErrDowngrade
	}
	h.seen[pair] = c
	return nil
}
