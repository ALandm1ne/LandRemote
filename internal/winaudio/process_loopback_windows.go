//go:build windows && cgo && !landremote_no_process_loopback

package winaudio

/*
#include "process_loopback_abi_windows.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/audio"
)

// Compiled capability only. No production caller opts into this backend.
const processLoopbackAvailable = true

type processCapture struct {
	h *C.lr_process_capture
	f captureFormat
}

func openProcessLoopback(check func() error) (captureSource, error) {
	return openProcessUntil(check, time.Now().Add(2*time.Second))
}

func openProcessUntil(check func() error, deadline time.Time) (captureSource, error) {
	// x/sys reports every nonzero HRESULT as an error. S_FALSE is a
	// successful nested initialization and requires its own CoUninitialize.
	if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil && !errors.Is(err, syscall.Errno(1)) {
		return nil, fmt.Errorf("audio capture: initialize MTA: %w", err)
	}
	active := func() error {
		if err := check(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return errActivationTimeout
		}
		return nil
	}
	h, retry, err := activateProcess(active, deadline, C.LR_PROCESS_PCM16)
	if retry {
		h, _, err = activateProcess(active, deadline, C.LR_PROCESS_FLOAT32)
	}
	if err != nil {
		windows.CoUninitialize()
		return nil, err
	}
	f := C.lr_process_format(h)
	d := &processCapture{h: h, f: captureFormat{int(f.rate), int(f.channels), int(f.buffer_frames), audio.StereoFLFR}}
	if err := active(); err != nil {
		d.close()
		return nil, err
	}
	if f.rate != audio.SampleRate || f.channels != audio.Channels {
		d.close()
		return nil, errCaptureBounds
	}
	if _, err := captureBufferSize(d.f); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

// Each attempt owns one activation. A second call always acquires a fresh
// IAudioClient and shares the original logical open's absolute deadline.
func activateProcess(active func() error, deadline time.Time, kind C.uint32_t) (*C.lr_process_capture, bool, error) {
	if err := active(); err != nil {
		return nil, false, err
	}
	var a *C.lr_process_activation
	var detail nativeCaptureError
	result := C.lr_process_begin(&a, &detail)
	if result != C.LR_AUDIO_OK {
		return nil, false, captureStatus(result, detail)
	}
	defer C.lr_process_activation_close(a)
	for {
		if err := active(); err != nil {
			return nil, false, err
		}
		remaining := min(time.Until(deadline), captureWaitLimit)
		if remaining <= 0 {
			return nil, false, errActivationTimeout
		}
		ms := (remaining + time.Millisecond - 1) / time.Millisecond
		result = C.lr_process_poll(a, C.uint32_t(ms), &detail)
		if result == C.LR_AUDIO_PENDING {
			continue
		}
		if result != C.LR_AUDIO_OK {
			return nil, false, captureStatus(result, detail)
		}
		// Cancellation and timeout win even when completion was synchronous.
		if err := active(); err != nil {
			return nil, false, err
		}
		var h *C.lr_process_capture
		result = C.lr_process_finish(a, kind, &h, &detail)
		retry := result == C.LR_AUDIO_UNSUPPORTED && detail.stage == C.LR_PROCESS_INITIALIZE &&
			detail.hr == C.LR_PROCESS_UNSUPPORTED_FORMAT
		return h, retry, captureStatus(result, detail)
	}
}

func (d *processCapture) format() captureFormat { return d.f }

func (d *processCapture) start() error {
	var detail nativeCaptureError
	result := C.lr_process_start(d.h, &detail)
	return captureStatus(result, detail)
}

func (d *processCapture) wait(ctx context.Context, limit time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var detail nativeCaptureError
	ms := (max(limit, 0) + time.Millisecond - 1) / time.Millisecond
	result := C.lr_process_wait(d.h, C.uint32_t(ms), &detail)
	if result == C.LR_AUDIO_TIMEOUT {
		return errCaptureWaitTimeout
	}
	return captureStatus(result, detail)
}

func (d *processCapture) read(dst []float32) (capturePacket, error) {
	var detail nativeCaptureError
	var packet nativeCapturePacket
	result := C.lr_process_read(d.h, ptr(dst), C.uint32_t(len(dst)/audio.Channels), &packet, &detail)
	return captureResult(result, packet, detail)
}

func (d *processCapture) close() {
	if d.h != nil {
		C.lr_process_close(d.h)
		d.h = nil
		windows.CoUninitialize()
	}
}
