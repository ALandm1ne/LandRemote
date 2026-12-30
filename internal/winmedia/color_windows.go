//go:build windows && cgo

package winmedia

/*
#include "color_pipeline.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

func nativeHDRSpec(codec string, w, h, fps int) C.LRVideoSpecV1 {
	id, chroma := (streamFormat{codec: codec}).native()
	return C.LRVideoSpecV1{
		size: C.sizeof_LRVideoSpecV1, version: 1, codec: C.uint32_t(id), chroma: C.uint32_t(chroma),
		bit_depth: 10, pixel_format: C.LR_PIX_P010, color_encoding: C.LR_ENCODING_PQ2020,
		width: C.uint32_t(w), height: C.uint32_t(h), fps: C.uint32_t(fps), level: 51,
	}
}

func nativeHDRRate(fps int, request uint32) C.LRRateSpecV1 {
	target, peak, vbv := hdrRate(fps, request)
	return C.LRRateSpecV1{size: C.sizeof_LRRateSpecV1, version: 1, fps: C.uint32_t(fps),
		target_bps: C.uint32_t(target), peak_bps: C.uint32_t(peak), vbv_bits: C.uint32_t(vbv), initial_delay_bits: C.uint32_t(vbv)}
}

type hdrOpenError struct {
	codec     string
	nvenc, mf uint32
}

func (e hdrOpenError) Error() string {
	return fmt.Sprintf("open %s P010 encoder (NVENC 0x%08x, MF 0x%08x)", e.codec, e.nvenc, e.mf)
}

// The two hardware paths have identical input contracts. No byte fallback
// can preserve absolute PQ values or the capture device identity.
func openHDREncoder(ctl SourceControl, w, h, fps int, request uint32, device unsafe.Pointer, generation uint64) (*transform, error) {
	f := ctl.VideoFormat
	if !ctl.hdr10() || device == nil || generation == 0 || P010FrameBytes(w, h) == 0 ||
		w > int(f.MaxWidth) || h > int(f.MaxHeight) || fps < MinFPSCap || fps > int(f.MaxFPS) {
		return nil, errors.New("invalid HDR10 capture device, generation or dimensions")
	}
	spec := nativeHDRSpec(f.Codec, w, h, fps)
	rate := nativeHDRRate(fps, resolveBitrate(TargetBitrate(w, h, fps), request))
	var p *C.LRGPUEncoder
	backend := "NVENC"
	if nv := C.lr_nvenc_open_v2(device, &spec, &rate, &p); nv != 0 {
		backend = "MF"
		if mf := C.lr_mf_open_gpu_encoder_v1(device, &spec, &rate, &p); mf != 0 {
			return nil, hdrOpenError{f.Codec, uint32(nv), uint32(mf)}
		}
	}
	return &transform{
		gpu: p, device: device, Name: "hardware (" + backend + " P010 HDR10)", FPS: fps,
		targetBitrate: uint32(rate.target_bps), bitrateLimit: hdrMaxTarget,
		frame: C.LRGPUFrameV1{size: C.sizeof_LRGPUFrameV1, version: 1, pixel_format: spec.pixel_format,
			encoding: spec.color_encoding, width: spec.width, height: spec.height, generation: C.uint64_t(generation)},
	}, nil
}
