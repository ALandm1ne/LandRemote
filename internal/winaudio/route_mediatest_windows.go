//go:build windows && cgo && landremote_mediatest

package winaudio

/*
#cgo CXXFLAGS: -DLR_AUDIO_MEDIATEST
#include "wasapi_windows.h"
#include <stddef.h>
void lr_audio_test_activations(const uint64_t *times, uint8_t *accepted, size_t count);
int lr_audio_test_write(unsigned point, uint32_t *out);
int lr_audio_test_format(uint32_t rate, uint16_t channels, uint32_t mask, uint16_t bits);
int lr_audio_test_notifications(lr_audio_watch_sample_v1 *out);
unsigned lr_audio_test_enumeration(unsigned arm);
void lr_audio_test_delay(lr_audio_control_v1 *control, uint32_t stage, uint32_t ms);
*/
import "C"

func testNativeActivations(at []uint64) []uint8 {
	accepted := make([]uint8, len(at))
	C.lr_audio_test_activations((*C.uint64_t)(&at[0]), (*C.uint8_t)(&accepted[0]), C.size_t(len(at)))
	return accepted
}

func testNativeWrite(point int) (int, [8]uint32) {
	var result [8]uint32
	code := C.lr_audio_test_write(C.uint(point), (*C.uint32_t)(&result[0]))
	return int(code), result
}

func testNativeFormat(rate, channels, mask, bits int) bool {
	return C.lr_audio_test_format(C.uint32_t(rate), C.uint16_t(channels), C.uint32_t(mask), C.uint16_t(bits)) != 0
}

func testNativeNotifications() (int, nativeWatchSample) {
	var sample nativeWatchSample
	result := C.lr_audio_test_notifications(&sample)
	return int(result), sample
}

func testNativeDelay(c *wasapiControl, stage, ms uint32) {
	C.lr_audio_test_delay(c.h, C.uint32_t(stage), C.uint32_t(ms))
}

func testNativeEnumeration(arm bool) bool {
	return C.lr_audio_test_enumeration(C.uint(nativeFlag(arm))) == 2
}
