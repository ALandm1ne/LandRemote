//go:build windows && cgo && landremote_mediatest

package winaudio

/*
#cgo CXXFLAGS: -DLR_AUDIO_MEDIATEST
#include <stdint.h>
float lr_audio_test_pcm(unsigned bytes, unsigned bits, float sample, uint32_t *encoded);
*/
import "C"

func testPCM(bytes, bits int, sample float32) (uint32, float32) {
	var packed C.uint32_t
	value := C.lr_audio_test_pcm(C.uint(bytes), C.uint(bits), C.float(sample), &packed)
	return uint32(packed), float32(value)
}
