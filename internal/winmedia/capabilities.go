package winmedia

// Hardware probes use uppercase IDs. CanonicalCodecName maps them to session IDs.
type VideoCodec string

const (
	CodecH264 VideoCodec = "H264"
	CodecHEVC VideoCodec = "HEVC"
	CodecAV1  VideoCodec = "AV1"

	ColorSDR   = "SDR_BT709"
	ColorHDR10 = "HDR10_PQ_BT2020"
)

// Each flag represents a complete mode. YUV444 means eight-bit 4:4:4.
// P010 plus YUV444 does not imply support for ten-bit 4:4:4.
type CodecFormats struct {
	NV12, P010, YUV444 bool
}

// Supports10Bit and Supports444 summarize either direction for diagnostics.
// Negotiation uses the host's EncodeFormats and controller's DecodeFormats.
type CodecSupport struct {
	EncodeHardware, DecodeHardware bool
	Supports10Bit, Supports444     bool
	EncodeFormats, DecodeFormats   CodecFormats
	BackendName                    string
	Notes                          []string
}

type OutputCapabilities struct {
	Primary                                  bool
	Width, Height                            uint32
	BitsPerColor                             uint32 // zero if GetDesc1 was unavailable
	ColorSpace                               string
	HDRCapable                               bool    // positive evidence, even if SDR is active
	HDRCapabilityKnown                       bool    // false when Windows provided no definitive answer
	HDRActive                                bool    // Windows may report a PQ space while HDR is inactive
	MaxLuminance, MinLuminance               float32 // cd/m², zero if unknown
	MaxFullFrameLuminance, SDRWhiteNits      float32
	WhiteKnown, TargetUnambiguous, WideColor bool
}

type AdapterCapabilities struct {
	Description string
	VendorID    uint32
	LUID        uint64 `json:"-"` // local device selection only
	Outputs     []OutputCapabilities
	Codecs      map[VideoCodec]CodecSupport // NVENC, DXVA, and adapter-filtered hardware MFTs
	Notes       []string
}

type HardwareCapabilities struct {
	Adapters []AdapterCapabilities
	// Codecs is the union of device probes and system-wide hardware MFT
	// registrations, with HEVC decode restricted to tested surface opens
	// on the default device. Actual size and presentation still need validation.
	Codecs          map[VideoCodec]CodecSupport
	MediaFoundation map[VideoCodec]CodecSupport
	HDRActive       bool // primary output is currently in HDR10 mode
	Notes           []string
}

// CanonicalCodecName returns the session identifier for a known hardware codec.
func CanonicalCodecName(codec VideoCodec) string {
	switch codec {
	case CodecH264:
		return "h264"
	case CodecHEVC:
		return "hevc"
	case CodecAV1:
		return "av1"
	}
	return ""
}

// EncodeFormats and DecodeFormats return independent snapshots of probed
// modes. Summary flags do not establish support in a specific direction.
func (h HardwareCapabilities) EncodeFormats() map[string]CodecFormats {
	return h.directionalFormats(true)
}
func (h HardwareCapabilities) DecodeFormats() map[string]CodecFormats {
	return h.directionalFormats(false)
}

func (h HardwareCapabilities) directionalFormats(encode bool) map[string]CodecFormats {
	result := make(map[string]CodecFormats)
	for codec, support := range h.Codecs {
		name := CanonicalCodecName(codec)
		hardware, modes := support.DecodeHardware, support.DecodeFormats
		if encode {
			hardware, modes = support.EncodeHardware, support.EncodeFormats
		}
		if name != "" && hardware && modes != (CodecFormats{}) {
			result[name] = modes
		}
	}
	return result
}
