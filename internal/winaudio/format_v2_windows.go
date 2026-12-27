//go:build windows && cgo

package winaudio

/*
#cgo landremote_mediatest CFLAGS: -DLR_AUDIO_MEDIATEST
#include "wasapi_windows.h"
#ifdef LR_AUDIO_MEDIATEST
int lr_audio_test_format_v2(void);
#else
static inline int lr_audio_test_format_v2(void) { return -1; }
#endif
*/
import "C"

import (
	"errors"
	"unsafe"

	"landremote/internal/audio"
)

// Keep the actual C declarations visible to the ABI tests.
type nativeFormatV2 = C.lr_audio_format_v2
type nativeCaptureInfoV2 = C.lr_audio_capture_info_v2

func testNativeFormatV2() int { return int(C.lr_audio_test_format_v2()) }

func newFormatV2() nativeFormatV2 {
	return nativeFormatV2{size: C.uint32_t(unsafe.Sizeof(nativeFormatV2{}))}
}

type streamFormat struct {
	rate, channels, capacity int
	layout                   audio.ChannelLayout
}

var errStreamFormat = errors.New("audio: invalid native stream format")

// Check the actual application stream before converting any counts to int.
// The original device mix may differ and is never used to size Go buffers.
func parseStreamFormat(f nativeFormatV2) (streamFormat, error) {
	if f.size < newFormatV2().size || f.version != 2 || f.flags&^31 != 0 ||
		f.flags&C.LR_FORMAT_LAYOUT_KNOWN == 0 ||
		f.rate < 8000 || f.rate > 192000 || f.channels == 0 || f.channels > 8 ||
		f.buffer_frames == 0 || f.buffer_frames > 96000 || f.buffer_frames > f.rate/2 ||
		uint64(f.buffer_frames)*uint64(f.channels)*4 > 4<<20 {
		return streamFormat{}, errStreamFormat
	}
	ext := f.flags&C.LR_FORMAT_EXTENSIBLE != 0
	floating := f.flags&C.LR_FORMAT_FLOAT != 0
	if (!ext && f.channel_mask != 0) ||
		(floating && (f.container_bits != 32 || f.valid_bits != 32)) ||
		(f.container_bits != 16 && f.container_bits != 24 && f.container_bits != 32) ||
		(f.valid_bits != f.container_bits && !(ext && f.container_bits == 32 && f.valid_bits == 24)) ||
		(f.flags&C.LR_FORMAT_AUTOCONVERT != 0 &&
			(!floating || f.rate != 48000 || f.channels != 2 || f.flags&C.LR_FORMAT_CLOSEST != 0)) {
		return streamFormat{}, errStreamFormat
	}
	layout, err := audio.NormalizeLayout(int(f.channels), uint32(f.channel_mask), ext)
	if err != nil {
		return streamFormat{}, err
	}
	return streamFormat{int(f.rate), int(f.channels), int(f.buffer_frames), layout}, nil
}
