package rendezvous

import (
	"errors"
	"slices"
)

// VideoColor is the CICP projection of a signed format. It never contributes
// additional fields to VideoFormat or to its digest.
type VideoColor struct {
	Primaries uint8
	Transfer  uint8
	Matrix    uint8
	FullRange bool
}

// ResolveVideoColor checks the color/depth pair independently of live codec
// policy. Both negotiated Y'CbCr encodings use limited range.
func ResolveVideoColor(f VideoFormat) (VideoColor, error) {
	switch {
	case f.ColorSpace == ColorSpaceSDR && (f.BitDepth == 8 || f.BitDepth == 10):
		return VideoColor{Primaries: 1, Transfer: 1, Matrix: 1}, nil
	case f.ColorSpace == ColorSpaceHDR10 && f.BitDepth == 10:
		return VideoColor{Primaries: 9, Transfer: 16, Matrix: 9}, nil
	}
	return VideoColor{}, errors.New("video: unsupported color space or depth")
}

// HDR10VideoFormat is the product ceiling for HEVC Main10, Main Tier 5.1.
// It is a template only. Each endpoint must supply its actual tested limits.
func HDR10VideoFormat() VideoFormat {
	return VideoFormat{
		Codec: VideoCodecHEVC, Profile: "main10", Level: 51, Chroma: Chroma420, BitDepth: 10,
		ColorSpace: ColorSpaceHDR10, Framing: FramingAnnexB,
		MaxWidth: 3840, MaxHeight: 2160, MaxFPS: 60, MaxAU: maxVideoAU, FrameProof: true,
	}
}

// Only ceilings and proof may narrow. Compare every other signed field,
// including level, even if the generic wire grammar gains new modes.
func sameVideoMode(a, b VideoFormat) bool {
	b.MaxWidth, b.MaxHeight = a.MaxWidth, a.MaxHeight
	b.MaxFPS, b.MaxAU, b.FrameProof = a.MaxFPS, a.MaxAU, a.FrameProof
	return a == b
}

// ValidateLiveVideoFormat restricts the generic wire grammar to modes used
// by color-aware negotiation. HEVC SDR retains its existing level semantics.
func ValidateLiveVideoFormat(f VideoFormat) error {
	if err := ValidateVideoFormat(f); err != nil {
		return err
	}
	if f.ColorSpace == ColorSpaceHDR10 {
		top := HDR10VideoFormat()
		if !sameVideoMode(f, top) || !f.FrameProof ||
			f.MaxWidth == 0 || f.MaxWidth%2 != 0 || f.MaxWidth > top.MaxWidth ||
			f.MaxHeight == 0 || f.MaxHeight%2 != 0 || f.MaxHeight > top.MaxHeight ||
			f.MaxFPS < 15 || f.MaxFPS > top.MaxFPS || f.MaxAU == 0 {
			return errors.New("video: invalid HDR10 mode, limits or proof")
		}
		return nil
	}
	if f.Codec == VideoCodecHEVC && f.BitDepth == 8 || sameVideoMode(f, BaselineH264VideoFormat()) {
		return nil
	}
	return errors.New("video: unsupported live SDR mode")
}

type VideoIntent struct {
	PreferredCodec string
	Prefer444      bool
	AllowHDR       bool
	ControlMode    bool
	SoftwareOnly   bool
}

// LocalVideoMode describes one complete encode or decode path. Available
// includes current target and presentation constraints. In particular the
// host must withdraw SDR 444 on an HDR source, even with HDR streaming off.
type LocalVideoMode struct {
	Format    VideoFormat
	Available bool
}

// LocalHDRCapabilities applies to one verified target on one endpoint.
// PipelineVerified covers the whole FP16 -> P010 -> Main10 capture path or
// the DXVA P010 -> PQ + UI presentation path, including all backend switches.
// The signed Hello/Ready event capability still requires peer confirmation.
type LocalHDRCapabilities struct {
	Enabled          bool
	TargetVerified   bool
	HDR10Active      bool
	SameDevice       bool
	PipelineVerified bool
	VideoColorEvents uint8
}

func (c LocalHDRCapabilities) Mode(f VideoFormat) LocalVideoMode {
	return LocalVideoMode{
		Format: f,
		Available: c.Enabled && c.TargetVerified && c.HDR10Active && c.SameDevice &&
			c.PipelineVerified && c.VideoColorEvents == VideoColorEventsV1 &&
			f.ColorSpace == ColorSpaceHDR10 && ValidateLiveVideoFormat(f) == nil,
	}
}

var errNoVideoBaseline = errors.New("video: no usable H.264 SDR baseline")

// Live candidates are already validated. The two endpoints share this
// ordering even if their hardware enumerates the paths in different orders.
func videoPriority(f VideoFormat) int {
	switch {
	case f.ColorSpace == ColorSpaceHDR10:
		return 0
	case f.Chroma == Chroma444:
		return 1
	case f.Codec == VideoCodecHEVC:
		return 2
	default:
		return 3 // H.264 High 420
	}
}

func (h VideoHelloV2) allows(f VideoFormat, control bool) bool {
	if control && !f.FrameProof || ValidateLiveVideoFormat(f) != nil {
		return false
	}
	if f.Codec == VideoCodecH264 {
		return true
	}
	return (h.PreferredCodec == "" || h.PreferredCodec == VideoCodecAuto || h.PreferredCodec == f.Codec) &&
		(f.Chroma != Chroma444 || h.Prefer444)
}

// BuildVideoOffer uses actual per-direction limits without inventing a
// default baseline, combining devices, or modifying the caller's modes.
func BuildVideoOffer(modes []LocalVideoMode, intent VideoIntent) (VideoHelloV2, error) {
	codec, ok := NormalizeVideoCodec(intent.PreferredCodec)
	if intent.PreferredCodec == "" {
		codec = VideoCodecAuto
	} else if !ok {
		return VideoHelloV2{}, errors.New("video: unknown preferred codec")
	}
	if intent.SoftwareOnly {
		codec = VideoCodecH264
	}
	h := VideoHelloV2{PreferredCodec: codec, Prefer444: intent.Prefer444}
	for _, m := range modes {
		f := m.Format
		if !m.Available || !h.allows(f, intent.ControlMode) || f.ColorSpace == ColorSpaceHDR10 && !intent.AllowHDR {
			continue
		}
		if !slices.Contains(h.Formats, f) {
			h.Formats = append(h.Formats, f)
		}
	}
	slices.SortStableFunc(h.Formats, func(a, b VideoFormat) int { return videoPriority(a) - videoPriority(b) })
	if len(h.Formats) == 0 || h.Formats[len(h.Formats)-1].Codec != VideoCodecH264 {
		return VideoHelloV2{}, errNoVideoBaseline
	}
	return h, nil
}

func intersectVideoFormat(a, b VideoFormat) (VideoFormat, bool) {
	if !sameVideoMode(a, b) {
		return VideoFormat{}, false
	}
	a.MaxWidth = videoLimit(a.MaxWidth, b.MaxWidth)
	a.MaxHeight = videoLimit(a.MaxHeight, b.MaxHeight)
	a.MaxFPS = videoLimit(a.MaxFPS, b.MaxFPS)
	a.MaxAU = videoLimit(a.MaxAU, b.MaxAU)
	a.FrameProof = a.FrameProof && b.FrameProof
	return a, ValidateLiveVideoFormat(a) == nil
}

// SelectVideoMode requires a mutually usable, explicitly offered fallback
// before accepting any enhanced mode. Neither endpoint can repair invalid
// advertised limits by intersecting them with a valid local template.
func SelectVideoMode(hello VideoHelloV2, modes []LocalVideoMode, control bool) (VideoFormat, error) {
	hdrSource := slices.ContainsFunc(modes, func(m LocalVideoMode) bool {
		return m.Available && m.Format.ColorSpace == ColorSpaceHDR10
	})
	var best VideoFormat
	var baseline bool
	for _, offered := range hello.Formats {
		if !hello.allows(offered, control) || hdrSource && offered.Chroma == Chroma444 {
			continue
		}
		for _, m := range modes {
			if !m.Available || !hello.allows(m.Format, control) {
				continue
			}
			f, ok := intersectVideoFormat(offered, m.Format)
			if !ok {
				continue
			}
			if f.Codec == VideoCodecH264 {
				baseline = true
			}
			if best.Codec == "" || videoPriority(f) < videoPriority(best) {
				best = f
			}
		}
	}
	if !baseline {
		return VideoFormat{}, errNoVideoBaseline
	}
	return best, nil
}

// SelectVideoBaseline repeats the intersection using only the original
// H.264 entries. The pinned Hello remains unchanged for signed recovery.
func SelectVideoBaseline(hello VideoHelloV2, modes []LocalVideoMode, control bool) (VideoFormat, error) {
	hello.PreferredCodec = VideoCodecH264
	return SelectVideoMode(hello, modes, control)
}

// ValidateVideoSelection checks the signed Ready format against the original
// offer. Envelope identity, event capabilities and digest are checked above
// this layer, independently of the controller's mode limits.
func ValidateVideoSelection(hello VideoHelloV2, selected VideoFormat, control bool) error {
	if !hello.allows(selected, control) {
		return errors.New("video: unsupported selection")
	}
	var baseline, matched bool
	for _, offered := range hello.Formats {
		if !hello.allows(offered, control) {
			continue
		}
		if offered.Codec == VideoCodecH264 {
			baseline = true
		}
		if f, ok := intersectVideoFormat(offered, selected); ok && f == selected {
			matched = true
		}
	}
	if !baseline {
		return errNoVideoBaseline
	}
	if !matched {
		return errors.New("video: selection outside controller offer")
	}
	return nil
}
