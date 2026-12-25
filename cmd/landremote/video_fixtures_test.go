package main

import (
	"bytes"
	"context"
	"sync/atomic"

	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// Synthetic frames are also used by pipe and display tests without native codecs.
func videoTestIDR(size int) []byte {
	au := []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x34, 0, 0, 0, 1, 0x68, 0x22, 0, 0, 0, 1, 0x65}
	return append(au, bytes.Repeat([]byte{0x55}, size)...)
}

func hevcTestKey(kind byte, size int) []byte {
	var au []byte
	for _, k := range []byte{32, 33, 34, kind} {
		au = append(au, 0, 0, 0, 1, k<<1, 1, 0x88)
	}
	return append(au, bytes.Repeat([]byte{0x55}, size)...)
}

func hevcTestCaps(proof bool) rendezvous.VideoEndpointCaps {
	caps := baselineVideoCaps()
	caps.Codecs["hevc"] = rendezvous.VideoCodecCaps{NV12: true, YUV444: true, FrameProof: proof}
	return caps
}

func pairedTestParameterSets() []byte {
	return []byte{
		0, 0, 0, 1, 0x67, 0x64, 0, 0x1e,
		0, 0, 0, 1, 0x68, 0xce, 0x38, 0x80,
	}
}

func pairedTestIDR(stamp byte) []byte {
	return append(pairedTestParameterSets(), 0, 0, 0, 1, 0x65, stamp)
}

// The Qt and service loopbacks share a synthetic source that emits a
// one-byte picture marker, optionally prefixed by a presentation receipt.
// Complete just that fixture before RTP packetization, preserving its SEI.
func init() {
	wrapLoopbackSource = func(source captureSource) captureSource {
		marker := []byte{0, 0, 0, 1, 0x65, 0x55}
		return func(ctx context.Context, name string, key *atomic.Bool, emit func(winmedia.Sample) error, log winmedia.LogFunc, ctl winmedia.SourceControl) error {
			return source(ctx, name, key, func(s winmedia.Sample) error {
				if bytes.HasSuffix(s.Data, marker) {
					if picture, _, _, err := winmedia.ExtractFrameTag(s.Data); err == nil && bytes.Equal(picture, marker) {
						s.Data = append(pairedTestParameterSets(), s.Data...)
					}
				}
				return emit(s)
			}, log, ctl)
		}
	}
}
