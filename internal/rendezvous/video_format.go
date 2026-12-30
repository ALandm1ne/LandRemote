package rendezvous

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"landremote/internal/media"
)

const (
	VideoCodecAuto = "auto"
	VideoCodecH264 = "h264"
	VideoCodecHEVC = "hevc"
	VideoCodecAV1  = "av1"

	Chroma420       = "4:2:0"
	Chroma444       = "4:4:4"
	ColorSpaceSDR   = "sdr_bt709"
	ColorSpaceHDR10 = "hdr10_pq_bt2020"
	FramingAnnexB   = "annexb"
	FramingOBUSize  = "obu-size"

	maxVideoAU = 4 << 20
)

func NormalizeVideoCodec(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case VideoCodecAuto:
		return VideoCodecAuto, true
	case VideoCodecH264, "h.264":
		return VideoCodecH264, true
	case VideoCodecHEVC, "h265", "h.265":
		return VideoCodecHEVC, true
	case VideoCodecAV1:
		return VideoCodecAV1, true
	}
	return "", false
}

// VideoFormat is a concrete stream format and its negotiated upper bounds.
// Auto is a preference only. FrameProof requires a verified receipt path.
type VideoFormat struct {
	Codec      string `json:"codec"`
	Profile    string `json:"profile"`
	Level      int    `json:"level,omitempty"`
	Chroma     string `json:"chroma"`
	BitDepth   int    `json:"bit_depth"`
	ColorSpace string `json:"color_space"`
	Framing    string `json:"framing"`
	MaxWidth   uint32 `json:"max_width,omitempty"`
	MaxHeight  uint32 `json:"max_height,omitempty"`
	MaxFPS     uint32 `json:"max_fps,omitempty"`
	MaxAU      uint32 `json:"max_au,omitempty"`
	FrameProof bool   `json:"frame_proof,omitempty"`
}

type VideoHelloV2 struct {
	PreferredCodec string        `json:"preferred_codec,omitempty"`
	Prefer444      bool          `json:"prefer_444,omitempty"`
	Formats        []VideoFormat `json:"formats"`
}

type VideoReadyV2 struct {
	SelectionID string      `json:"selection_id"`
	Format      VideoFormat `json:"format"`
	Digest      string      `json:"digest"`
}

// VideoSDPV2 echoes the entire selection in both Offer and Answer.
type VideoSDPV2 VideoReadyV2

// VideoCodecCaps describes one direction after accounting for the source
// or output path. FrameProof must hold for every mode marked available.
type VideoCodecCaps struct {
	NV12, P010, YUV444, FrameProof bool
}

// VideoEndpointCaps uses canonical codec names. A zero dimension or frame
// rate adds no further constraint. The access unit ceiling is protocol-wide.
type VideoEndpointCaps struct {
	Codecs                      map[string]VideoCodecCaps
	MaxWidth, MaxHeight, MaxFPS uint32
}

func BaselineH264VideoFormat() VideoFormat {
	budget := media.ProductBudget()
	return VideoFormat{
		Codec: VideoCodecH264, Profile: "high", Level: 52, Chroma: Chroma420, BitDepth: 8,
		ColorSpace: ColorSpaceSDR, Framing: FramingAnnexB,
		MaxWidth: budget.MaxWidth, MaxHeight: budget.MaxHeight, MaxFPS: 240, MaxAU: maxVideoAU, FrameProof: true,
	}
}

// Digest hashes compact wire JSON in VideoFormat declaration order, including
// limits and proof support. Peers must still validate the signed tuple.
func (f VideoFormat) Digest() string {
	if codec, ok := NormalizeVideoCodec(f.Codec); ok {
		f.Codec = codec
	}
	data, _ := json.Marshal(f) // Only scalar strings, integers and a bool.
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// The table lists indivisible modes in offer order. P010 alone proves
// neither HDR output nor 10-bit 4:4:4 support.
type videoMode struct {
	codec, profile, chroma string
	depth                  int
	framing                string
}

var videoModes = [...]videoMode{
	{VideoCodecHEVC, "main_444", Chroma444, 8, FramingAnnexB},
	{VideoCodecH264, "high_444", Chroma444, 8, FramingAnnexB},
	{VideoCodecAV1, "main", Chroma420, 8, FramingOBUSize},
	{VideoCodecAV1, "main", Chroma420, 10, FramingOBUSize},
	{VideoCodecHEVC, "main", Chroma420, 8, FramingAnnexB},
	{VideoCodecHEVC, "main10", Chroma420, 10, FramingAnnexB},
	{VideoCodecH264, "high", Chroma420, 8, FramingAnnexB},
}

func ValidateVideoFormat(f VideoFormat) error {
	if f.Level < 0 || f.Level > 62 || f.MaxAU > maxVideoAU {
		return errors.New("video: invalid level or access unit limit")
	}
	// Zero means an omitted ceiling. Check each specified edge even when
	// the other is absent, and the pair together when both are present.
	top := media.ProductBudget()
	if f.MaxWidth == 1 || f.MaxHeight == 1 ||
		!media.FitsVideoDimensions(max(2, f.MaxWidth), max(2, f.MaxHeight), top.MaxWidth, top.MaxHeight) {
		return errors.New("video: invalid dimension limit")
	}
	if _, err := ResolveVideoColor(f); err != nil {
		return err
	}
	mode := videoMode{f.Codec, f.Profile, f.Chroma, f.BitDepth, f.Framing}
	if !slices.Contains(videoModes[:], mode) {
		return errors.New("video: unsupported codec, profile, chroma, depth or framing")
	}
	return nil
}

// supports is called only for validated modes.
func (c VideoCodecCaps) supports(f VideoFormat) bool {
	switch {
	case f.Chroma == Chroma444:
		return c.YUV444 && f.BitDepth == 8
	case f.BitDepth == 10:
		return c.P010
	default:
		return c.NV12
	}
}

// A missing upper bound never removes a bound set by the other endpoint.
func videoLimit(a, b uint32) uint32 {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

func (f VideoFormat) limitedBy(c VideoEndpointCaps) VideoFormat {
	f.MaxWidth = videoLimit(f.MaxWidth, c.MaxWidth)
	f.MaxHeight = videoLimit(f.MaxHeight, c.MaxHeight)
	f.MaxFPS = videoLimit(f.MaxFPS, c.MaxFPS)
	f.MaxAU = videoLimit(f.MaxAU, maxVideoAU)
	return f
}

// BuildControllerVideoOffer honors an explicit codec, with the proven
// H.264 path always last. Auto prefers requested 4:4:4, then AV1 and HEVC.
// Without an HDR output fact, P010 candidates describe SDR only.
func BuildControllerVideoOffer(caps VideoEndpointCaps, preferredCodec string, prefer444, controlMode bool) VideoHelloV2 {
	codec, ok := NormalizeVideoCodec(preferredCodec)
	if !ok {
		codec = VideoCodecAuto
	}
	hello := VideoHelloV2{PreferredCodec: codec, Prefer444: prefer444}
	baseline := BaselineH264VideoFormat()
	if caps.MaxWidth > 0 && caps.MaxWidth <= baseline.MaxHeight && caps.MaxHeight > baseline.MaxHeight {
		baseline.MaxWidth, baseline.MaxHeight = baseline.MaxHeight, baseline.MaxWidth
	}
	baseline = baseline.limitedBy(caps)
	for _, mode := range videoModes {
		if codec != VideoCodecAuto && codec != mode.codec {
			continue
		}
		if mode.chroma == Chroma444 && !prefer444 {
			continue
		}
		if mode.codec == VideoCodecH264 && mode.chroma == Chroma420 {
			continue
		}
		support := caps.Codecs[mode.codec]
		f := baseline
		f.Codec, f.Profile, f.Framing = mode.codec, mode.profile, mode.framing
		f.Chroma, f.BitDepth = mode.chroma, mode.depth
		f.FrameProof = support.FrameProof
		if !support.supports(f) || (controlMode && !f.FrameProof) {
			continue
		}
		hello.Formats = append(hello.Formats, f)
	}
	hello.Formats = append(hello.Formats, baseline)
	return hello
}

// NegotiateVideoFormat reports whether the result needs a v2 echo, including
// when a nonempty offer has to fall back to baseline. These legacy codec
// flags cannot establish HDR support. Use SelectVideoMode for that path.
func NegotiateVideoFormat(hello *VideoHelloV2, hostEncodeCaps VideoEndpointCaps, controlMode bool) (VideoFormat, bool) {
	if hello == nil || len(hello.Formats) == 0 {
		return BaselineH264VideoFormat(), false
	}
	for _, f := range hello.Formats {
		if f.ColorSpace != ColorSpaceSDR || ValidateVideoFormat(f) != nil {
			continue
		}
		support := hostEncodeCaps.Codecs[f.Codec]
		if !support.supports(f) {
			continue
		}
		f.FrameProof = f.FrameProof && support.FrameProof
		if controlMode && !f.FrameProof {
			continue
		}
		return f.limitedBy(hostEncodeCaps), true
	}
	return BaselineH264VideoFormat(), true
}

// VerifyVideoSDPAgreement runs after envelope verification. Only a pair
// of absent extensions denotes a legacy exchange.
func VerifyVideoSDPAgreement(ready *VideoReadyV2, sdp *VideoSDPV2) error {
	if ready == nil && sdp == nil {
		return nil
	}
	if ready == nil || sdp == nil || strings.TrimSpace(ready.SelectionID) == "" || ready.SelectionID != sdp.SelectionID {
		return errors.New("video: missing or mismatched selection")
	}
	if ready.Format.ColorSpace == ColorSpaceHDR10 {
		if err := ValidateLiveVideoFormat(ready.Format); err != nil {
			return err
		}
	} else if err := ValidateVideoFormat(ready.Format); err != nil {
		return err
	}
	if ready.Format != sdp.Format || ready.Digest != sdp.Digest || ready.Digest != ready.Format.Digest() {
		return errors.New("video: format or digest mismatch")
	}
	return nil
}
