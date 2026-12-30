//go:build windows && cgo

package winmedia

/*
#include "color_pipeline.h"
*/
import "C"

// QueryOutputColor reads the active HMONITOR, or the primary display for
// monitor == 0. Always re-query after a topology or advanced color change.
func QueryOutputColor(monitor uintptr) (OutputColorInfo, error) {
	var raw C.LROutputColor
	if err := status("query display color", C.lr_query_output_color(C.uintptr_t(monitor), &raw)); err != nil {
		return OutputColorInfo{}, err
	}
	info := raw.info
	return OutputColorInfo{
		AdapterLUID: uint64(raw.adapterLuid), TargetID: uint32(raw.targetId), SourceID: uint32(raw.sourceId),
		DXGIColorSpace: uint32(raw.colorSpace), Rotation: uint32(raw.rotation), BitsPerColor: uint32(info.bits_per_color),
		ColorSpace:   C.GoString(C.lr_output_space_name(raw.colorSpace)),
		MinLuminance: float32(info.min_nits), MaxLuminance: float32(info.max_nits), MaxFullFrameLuminance: float32(info.max_full_frame_nits),
		SDRWhiteNits: float32(info.sdr_white_nits), WideColor: raw.wideColor != 0,
		HDRCapable: info.flags&C.LR_COLOR_HDR_CAPABLE != 0, HDRCapabilityKnown: raw.hdrCapabilityKnown != 0,
		HDRActive: info.flags&C.LR_COLOR_HDR_ACTIVE != 0, WhiteKnown: info.flags&C.LR_COLOR_WHITE_KNOWN != 0,
		TargetUnambiguous: info.flags&C.LR_COLOR_TARGET_UNAMBIGUOUS != 0,
	}, nil
}
