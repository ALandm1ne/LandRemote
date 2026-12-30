package winmedia

import (
	"errors"
	"math"

	"landremote/internal/rendezvous"
)

// OutputColorInfo is a local snapshot. A 10-bit scanout alone establishes
// neither HDR capability nor an active PQ output. WhiteKnown distinguishes
// the calibrated SDR white from the 80 nit fallback.
type OutputColorInfo struct {
	AdapterLUID                                          uint64 `json:"-"`
	TargetID, SourceID                                   uint32 `json:"-"`
	DXGIColorSpace, BitsPerColor, Rotation               uint32
	ColorSpace                                           string
	MinLuminance, MaxLuminance, MaxFullFrameLuminance    float32
	SDRWhiteNits                                         float32
	HDRCapable, HDRCapabilityKnown, HDRActive, WideColor bool
	WhiteKnown, TargetUnambiguous                        bool
}

// CanCaptureHDR10 checks the active target and orientation. The capture texture,
// conversion, encoder and peer must independently support the selected mode.
func (o OutputColorInfo) CanCaptureHDR10(adapter uint64) bool {
	// CaptureColor::verifiedHDR accepts these two DXGI_MODE_ROTATION values.
	const rotationUnspecified, rotationIdentity = 0, 1
	return adapter != 0 && o.AdapterLUID == adapter && o.TargetUnambiguous &&
		o.ColorSpace == ColorHDR10 && o.HDRActive &&
		(o.Rotation == rotationUnspecified || o.Rotation == rotationIdentity)
}

// P010FrameBytes returns the packed size of both 16-bit planes. A mapped
// D3D11 resource uses its own RowPitch instead.
func P010FrameBytes(w, h int) int {
	if w < 2 || h < 2 || w%2 != 0 || h%2 != 0 || w > math.MaxInt/3/h {
		return 0
	}
	return w * h * 3
}

func (ctl SourceControl) hdr10() bool {
	return ctl.VideoFormat.ColorSpace == rendezvous.ColorSpaceHDR10
}

// Preserve the legacy zero value. A complete selection is the sole authority
// for 10-bit capture. No display, environment or codec hint can enable it.
func (ctl *SourceControl) resolveVideoFormat(mode string) error {
	f := ctl.VideoFormat
	if f == (rendezvous.VideoFormat{}) {
		return nil
	}
	if err := rendezvous.ValidateVideoFormat(f); err != nil {
		return err
	}
	if ctl.VideoCodec != "" && ctl.VideoCodec != f.Codec || ctl.Chroma444 && f.Chroma != rendezvous.Chroma444 {
		return errors.New("capture settings conflict with negotiated video format")
	}
	if ctl.hdr10() {
		if mode != "desktop" {
			return errors.New("HDR10 requires direct primary desktop capture")
		}
		// AV1 is a local media option. W2-B live negotiation remains
		// restricted to HEVC. Both adapters use the same 5.1 limits.
		switch f.Codec {
		case rendezvous.VideoCodecHEVC:
			if err := rendezvous.ValidateLiveVideoFormat(f); err != nil {
				return err
			}
		case rendezvous.VideoCodecAV1:
			if f.Level != 51 || !f.FrameProof || f.MaxWidth < 2 || f.MaxWidth%2 != 0 || f.MaxWidth > 3840 ||
				f.MaxHeight < 2 || f.MaxHeight%2 != 0 || f.MaxHeight > 2160 ||
				f.MaxFPS < MinFPSCap || f.MaxFPS > 60 || f.MaxAU == 0 {
				return errors.New("invalid AV1 Main 10-bit capture limits")
			}
		default:
			return errors.New("unsupported HDR10 encoder")
		}
	} else if f.BitDepth != 8 || f.Chroma == rendezvous.Chroma444 && f.Codec != rendezvous.VideoCodecHEVC {
		return errors.New("unsupported SDR encoder input format")
	}
	ctl.VideoCodec, ctl.Chroma444 = f.Codec, f.Chroma == rendezvous.Chroma444
	if f.Codec == rendezvous.VideoCodecH264 && f.Level != 0 {
		if f.Level < FallbackH264Level {
			return errors.New("unsupported H.264 level")
		}
		ctl.MaxH264Level = f.Level
	}
	return nil
}

func (ctl SourceControl) captureSize(w, h int) (int, int) {
	mw, mh := 3840, 2160
	if limit := ctl.VideoFormat.MaxWidth; limit != 0 {
		mw = min(mw, int(limit))
	}
	if limit := ctl.VideoFormat.MaxHeight; limit != 0 {
		mh = min(mh, int(limit))
	}
	return FitCaptureSize(w, h, mw, mh)
}

func (ctl SourceControl) maxSourceFPS(limit int) int {
	if fps := ctl.VideoFormat.MaxFPS; fps != 0 && fps < uint32(limit) {
		return int(fps)
	}
	return limit
}
