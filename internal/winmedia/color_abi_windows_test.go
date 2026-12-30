//go:build windows && cgo

package winmedia

import (
	"testing"
	"unsafe"
)

// Complements the C++ static_asserts in color_pipeline.h by verifying cgo's
// layout of the structures passed across the owner-thread boundary.
func TestColorABI(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("Win64 contract")
	}
	spec := nativeHDRSpec("hevc", 1920, 1080, 60)
	rate := nativeHDRRate(60, 60*Mbps)
	frame := transform{}.frame
	if unsafe.Sizeof(spec) != 48 || unsafe.Alignof(spec) != 4 || unsafe.Offsetof(spec.width) != 28 || unsafe.Offsetof(spec.flags) != 44 ||
		spec.size != 48 || spec.version != 1 || spec.codec != 2 || spec.chroma != 1 || spec.pixel_format != 3 || spec.color_encoding != 3 ||
		spec.bit_depth != 10 || spec.level != 51 || spec.flags != 0 {
		t.Fatalf("video spec %+v", spec)
	}
	if unsafe.Sizeof(rate) != 32 || unsafe.Alignof(rate) != 4 || unsafe.Offsetof(rate.fps) != 24 || rate.size != 32 || rate.version != 1 ||
		rate.target_bps != 32000000 || rate.peak_bps != 36800000 || rate.vbv_bits != rate.initial_delay_bits || rate.flags != 0 {
		t.Fatalf("rate %+v", rate)
	}
	if unsafe.Sizeof(frame) != 56 || unsafe.Alignof(frame) != 8 || unsafe.Offsetof(frame.generation) != 32 || unsafe.Offsetof(frame.texture) != 40 || unsafe.Offsetof(frame.lease) != 48 {
		t.Fatal("invalid GPU frame layout")
	}
}
