//go:build windows && cgo

package winmedia

/*
#include "capabilities.h"
*/
import "C"

import (
	"fmt"
	"strings"
	"unsafe"
)

func codecFormats(mask C.uint32_t) CodecFormats {
	return CodecFormats{
		NV12: mask&C.LR_CAP_420_8 != 0, P010: mask&C.LR_CAP_420_10 != 0,
		YUV444: mask&C.LR_CAP_444_8 != 0,
	}
}

func codecSupport(nv, dx, mfEnc, mfDec C.uint32_t) CodecSupport {
	var backends []string
	if nv != 0 {
		backends = append(backends, "NVENC")
	}
	if dx != 0 {
		backends = append(backends, "D3D11 DXVA")
	}
	if mfEnc|mfDec != 0 {
		backends = append(backends, "MF hardware MFT")
	}
	enc, dec := codecFormats(nv|mfEnc), codecFormats(dx|mfDec)
	s := CodecSupport{
		EncodeHardware: nv|mfEnc != 0, DecodeHardware: dx|mfDec != 0,
		EncodeFormats: enc, DecodeFormats: dec,
		Supports10Bit: enc.P010 || dec.P010, Supports444: enc.YUV444 || dec.YUV444,
		BackendName: strings.Join(backends, " + "),
	}
	if !s.EncodeHardware {
		s.Notes = append(s.Notes, "No matching hardware encoder reported")
	}
	if !s.DecodeHardware {
		s.Notes = append(s.Notes, "No matching hardware decoder reported")
	}
	if mfEnc&^nv != 0 || mfDec&^dx != 0 {
		s.Notes = append(s.Notes, "Some formats are based solely on hardware MFT registrations. Validate before streaming.")
	}
	return s
}

// DXVA profiles alone are insufficient for codecs that need an installed
// decoder extension. Keep the per-adapter probe data for diagnostics.
func applyDecoderRegistration(s CodecSupport, codec VideoCodec, registered bool) CodecSupport {
	if !registered && (codec == CodecHEVC || codec == CodecAV1) {
		s.DecodeFormats = CodecFormats{}
		s.DecodeHardware = false
		s.Supports10Bit = s.EncodeFormats.P010
		s.Supports444 = s.EncodeFormats.YUV444
		s.Notes = append(s.Notes, fmt.Sprintf("No %s decoder MFT is registered on this system", codec))
	}
	return s
}

func probeNote(notes *[]string, name string, hr C.int32_t) {
	if hr < 0 {
		*notes = append(*notes, fmt.Sprintf("%s probe incomplete (HRESULT 0x%08x)", name, uint32(hr)))
	}
}

// DecoderSupport reports actual HEVC surface opens, not decoded pixels.
type DecoderSupport struct {
	NV12HRESULT, AYUVHRESULT, P010HRESULT uint32
}

func (d DecoderSupport) Formats() CodecFormats {
	return CodecFormats{NV12: d.NV12HRESULT == 0, YUV444: d.AYUVHRESULT == 0, P010: d.P010HRESULT == 0}
}

// ProbeDecoderSupport borrows a video-capable ID3D11Device for the duration
// of this call. A nil device probes the default hardware adapter.
func ProbeDecoderSupport(device unsafe.Pointer) (DecoderSupport, error) {
	var raw C.LRDecoderCaps
	hr := C.lr_probe_decoder_caps((*C.struct_ID3D11Device)(device), &raw)
	return DecoderSupport{uint32(raw.nv12), uint32(raw.ayuv), uint32(raw.p010)}, status("probe HEVC decoder", hr)
}

// ProbeHardwareCapabilities queries local hardware without opening capture,
// activating MFTs, submitting video, or changing the desktop. Each native
// resource, including the COM apartment reference, lives within one CGO call.
// Successful NVENC format queries are cached by adapter LUID. Optional
// backend failures are reported in Notes so partial results survive.
func ProbeHardwareCapabilities() (HardwareCapabilities, error) {
	var raw C.LRHardwareCaps
	if err := status("probe video hardware", C.lr_probe_hardware(&raw)); err != nil {
		return HardwareCapabilities{}, err
	}
	caps := HardwareCapabilities{
		Codecs:          make(map[VideoCodec]CodecSupport),
		MediaFoundation: make(map[VideoCodec]CodecSupport),
	}
	probeNote(&caps.Notes, "DXGI", raw.dxgiStatus)
	probeNote(&caps.Notes, "Media Foundation", raw.mfStatus)
	codecs := [...]VideoCodec{CodecH264, CodecHEVC, CodecAV1}
	var nv, dx [3]C.uint32_t
	for i := range int(raw.adapterCount) {
		a := &raw.adapters[i]
		adapter := AdapterCapabilities{
			Description: C.GoString(&a.description[0]),
			VendorID:    uint32(a.vendorID), LUID: uint64(a.luid),
			Codecs: make(map[VideoCodec]CodecSupport),
		}
		probeNote(&adapter.Notes, "D3D11 video", a.videoStatus)
		probeNote(&adapter.Notes, "NVENC", a.nvencStatus)
		probeNote(&adapter.Notes, "Media Foundation adapter", a.mfStatus)
		for j, codec := range codecs {
			nv[j] |= a.nvenc[j]
			dx[j] |= a.dxva[j]
			adapter.Codecs[codec] = codecSupport(a.nvenc[j], a.dxva[j], a.mfEncode[j], a.mfDecode[j])
		}
		caps.Adapters = append(caps.Adapters, adapter)
	}
	for i := range int(raw.outputCount) {
		o := &raw.outputs[i]
		adapter := &caps.Adapters[o.adapterIndex]
		out := OutputCapabilities{
			Primary: o.primary != 0, Width: uint32(o.width), Height: uint32(o.height),
			BitsPerColor: uint32(o.bitsPerColor), ColorSpace: C.GoString(&o.colorSpace[0]),
			HDRCapable: o.hdrCapable != 0, HDRCapabilityKnown: o.hdrCapabilityKnown != 0, HDRActive: o.hdrActive != 0,
			MaxLuminance: float32(o.maxLuminance), MinLuminance: float32(o.minLuminance),
			MaxFullFrameLuminance: float32(o.maxFullFrameLuminance), SDRWhiteNits: float32(o.sdrWhiteNits),
			WhiteKnown: o.whiteKnown != 0, TargetUnambiguous: o.targetUnambiguous != 0, WideColor: o.wideColor != 0,
		}
		adapter.Outputs = append(adapter.Outputs, out)
		if out.Primary && out.HDRActive {
			caps.HDRActive = true
		}
	}
	for i, codec := range codecs {
		caps.MediaFoundation[codec] = codecSupport(0, 0, raw.mfEncode[i], raw.mfDecode[i])
		s := codecSupport(nv[i], dx[i], raw.mfEncode[i], raw.mfDecode[i])
		caps.Codecs[codec] = applyDecoderRegistration(s, codec, raw.mfDecodeRegistered[i] != 0)
	}
	return caps, nil
}
