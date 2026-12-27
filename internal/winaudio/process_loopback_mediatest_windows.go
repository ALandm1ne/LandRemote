//go:build windows && cgo && !landremote_no_process_loopback && landremote_mediatest

package winaudio

/*
#cgo CXXFLAGS: -DLR_AUDIO_MEDIATEST
#ifndef LR_AUDIO_MEDIATEST
#define LR_AUDIO_MEDIATEST 1
#endif
#include "process_loopback_abi_windows.h"
*/
import "C"

type processFixture = C.lr_process_fixture

const (
	processLoader      = C.LR_PROCESS_LOADER
	processHandler     = C.LR_PROCESS_HANDLER
	processFTM         = C.LR_PROCESS_FTM
	processEvent       = C.LR_PROCESS_EVENT
	processSubmit      = C.LR_PROCESS_SUBMIT
	processResult      = C.LR_PROCESS_RESULT
	processActivate    = C.LR_PROCESS_ACTIVATE
	processQuery       = C.LR_PROCESS_QUERY
	processInitialize  = C.LR_PROCESS_INITIALIZE
	processSize        = C.LR_PROCESS_BUFFER_SIZE
	processService     = C.LR_PROCESS_SERVICE
	processSetEvent    = C.LR_PROCESS_SET_EVENT
	processStart       = C.LR_PROCESS_START
	processNext        = C.LR_PROCESS_NEXT_PACKET
	processGet         = C.LR_PROCESS_GET_BUFFER
	processRelease     = C.LR_PROCESS_RELEASE_BUFFER
	processUnsupported = C.LR_PROCESS_UNSUPPORTED_FORMAT
	processLimit       = C.LR_AUDIO_LIMIT
	processDenied      = C.LR_AUDIO_ACCESS_DENIED
	processPending     = C.LR_AUDIO_PENDING
)

func testProcessInstall() *processFixture { return C.lr_process_test_install() }
func testProcessComplete() int            { return int(C.lr_process_test_complete()) }
func testProcessUninstall() int           { return int(C.lr_process_test_uninstall()) }

func testProcessFault(f *processFixture, stage, hr uint32) {
	f.fault_stage, f.fault_hr = C.uint32_t(stage), C.uint32_t(hr)
}

func testProcessInvalidOutputs() bool {
	detail := nativeCaptureError{stage: 1, hr: 2, flags: 3}
	packet := nativeCapturePacket{frames: 1, flags: 2, device_position: 3, qpc_100ns: 4}
	return C.lr_process_begin(nil, &detail) == C.LR_AUDIO_BAD_STATE && detail == (nativeCaptureError{}) &&
		C.lr_process_read(nil, nil, 0, &packet, nil) == C.LR_AUDIO_BAD_STATE && packet == (nativeCapturePacket{}) &&
		C.lr_process_poll(nil, 0, nil) == C.LR_AUDIO_BAD_STATE &&
		C.lr_process_finish(nil, 0, nil, nil) == C.LR_AUDIO_BAD_STATE &&
		C.lr_process_start(nil, nil) == C.LR_AUDIO_BAD_STATE &&
		C.lr_process_wait(nil, 0, nil) == C.LR_AUDIO_BAD_STATE
}

// Inspect each native failure before Go wraps it. On success require a
// single transfer, even when completion ran synchronously in begin.
func testProcessAttempt() (int, uint32, uint32) {
	var a *C.lr_process_activation
	var h *C.lr_process_capture
	var detail nativeCaptureError
	status := C.lr_process_begin(&a, &detail)
	if a != nil {
		defer C.lr_process_activation_close(a)
	}
	if (status == C.LR_AUDIO_OK) != (a != nil) {
		return -1, 0, 0
	}
	if status == C.LR_AUDIO_OK {
		status = C.lr_process_poll(a, 0, &detail)
	}
	if status == C.LR_AUDIO_OK {
		status = C.lr_process_finish(a, C.LR_PROCESS_PCM16, &h, &detail)
		if h != nil {
			defer C.lr_process_close(h)
		}
		if (status == C.LR_AUDIO_OK) != (h != nil) {
			return -2, 0, 0
		}
		var duplicate *C.lr_process_capture
		var again nativeCaptureError
		if C.lr_process_finish(a, C.LR_PROCESS_PCM16, &duplicate, &again) != C.LR_AUDIO_BAD_STATE || duplicate != nil {
			return -3, 0, 0
		}
	}
	if status == C.LR_AUDIO_OK {
		status = C.lr_process_start(h, &detail)
	}
	return int(status), uint32(detail.stage), uint32(detail.hr)
}
