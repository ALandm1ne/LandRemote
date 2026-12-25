//go:build windows && cgo

package winaudio

/*
#cgo CXXFLAGS: -std=c++17 -O2 -fno-exceptions -fno-rtti
#cgo LDFLAGS: -lole32 -loleaut32 -luuid
#include "wasapi_windows.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/audio"
)

const Available = true

func audioStatus(op string, status C.int) error {
	switch status {
	case C.LR_AUDIO_OK:
		return nil
	case C.LR_AUDIO_DEVICE_INVALIDATED:
		return errChanged
	default:
		return fmt.Errorf("audio: %s failed (status %d)", op, int(status))
	}
}

func ptr(p []float32) *C.float { return (*C.float)(unsafe.Pointer(unsafe.SliceData(p))) }

// Each attempt owns its COM objects and releases them before the retry delay.
func runEndpoint(ctx context.Context, kind string, logf LogFunc, attempt func(opened func(rate, channels int)) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	waiting := false
	opened := func(rate, channels int) {
		waiting = false
		if logf != nil {
			logf("audio %s: opened (%d Hz, %d ch)", kind, rate, channels)
		}
	}
	for ctx.Err() == nil {
		err := attempt(opened)
		if !errors.Is(err, errChanged) {
			return err
		}
		if !waiting && logf != nil {
			logf("audio %s: default device unavailable or changed; reopening", kind)
		}
		waiting = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func RunLoopbackCapture(ctx context.Context, logf LogFunc, onFrame func([]float32, bool) error) error {
	if onFrame == nil {
		return errors.New("audio capture: missing frame callback")
	}
	return runEndpoint(ctx, "capture", logf, func(opened func(int, int)) error {
		var h *C.lr_audio_capture
		if err := audioStatus("open capture", C.lr_audio_capture_open(&h)); err != nil {
			return err
		}
		defer C.lr_audio_capture_close(h)
		f := C.lr_audio_capture_format(h)
		opened(int(f.rate), int(f.channels))
		return capturePackets(ctx, h, f, onFrame)
	})
}

func capturePackets(ctx context.Context, h *C.lr_audio_capture, f C.lr_audio_format, onFrame func([]float32, bool) error) error {
	r := audio.NewLinearResampler(int(f.rate), int(f.channels), audio.SampleRate, audio.Channels)
	raw := make([]float32, int(f.buffer_frames)*int(f.channels))
	var converted []float32
	var acc audio.FrameAccumulator
	var clock idleClock
	clock.packet(time.Now())
	idle := false
	emit := func(frame []float32) error { return onFrame(frame, audio.IsSilent(frame)) }
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if C.lr_audio_capture_device_changed(h) != 0 {
			return errChanged
		}
		var n C.uint32_t
		var silent C.int
		status := C.lr_audio_capture_read(h, ptr(raw), f.buffer_frames, &n, &silent)
		if status != C.LR_AUDIO_AGAIN {
			if err := audioStatus("read loopback", status); err != nil {
				return err
			}
			clock.packet(time.Now())
			idle = false
			converted = r.Process(raw[:int(n)*int(f.channels)], converted)
			if err := acc.Push(converted, emit); err != nil {
				return err
			}
			continue // drain all ready packets before sleeping
		}
		now := time.Now()
		for clock.due(now) && ctx.Err() == nil {
			if !idle {
				r.Reset()
				idle = true
			}
			// Pad the last partial real frame before emitting whole idle frames.
			if err := acc.PadSilence(emit); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

// OpenRenderSink returns after the first open attempt. A missing endpoint is
// recoverable. Close reports any subsequent permanent render failure.
func OpenRenderSink(ctx context.Context, logf LogFunc, pullFrame func([]float32) bool) (*RenderSink, error) {
	return startRender(ctx, logf, pullFrame, func(id string) (*renderDevice, error) {
		return openWASAPI(id, logf)
	})
}

// ListOutputDevices reads active console render endpoints without activating
// a client. Copy each pair of strings before advancing the COM enumerator.
func ListOutputDevices() ([]OutputDevice, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var h *C.lr_audio_outputs
	var count C.uint32_t
	if err := audioStatus("enumerate outputs", C.lr_audio_outputs_open(&h, &count)); err != nil {
		return nil, err
	}
	defer C.lr_audio_outputs_close(h)
	devices := make([]OutputDevice, 0, int(count))
	for i := range count {
		var info C.lr_audio_output
		status := C.lr_audio_outputs_at(h, i, &info)
		if status == C.LR_AUDIO_DEVICE_INVALIDATED {
			continue // disappeared between enumeration and property lookup
		}
		if err := audioStatus("read output", status); err != nil {
			return nil, err
		}
		devices = append(devices, OutputDevice{
			ID:        windows.UTF16PtrToString((*uint16)(unsafe.Pointer(info.id))),
			Name:      windows.UTF16PtrToString((*uint16)(unsafe.Pointer(info.name))),
			IsDefault: info.is_default != 0, Active: true,
		})
	}
	return devices, nil
}

type wasapiDriver struct {
	h        *C.lr_audio_render
	channels int
}

func openWASAPI(id string, logf LogFunc) (*renderDevice, error) {
	var requested *uint16
	if id != "" {
		var err error
		requested, err = windows.UTF16PtrFromString(id)
		if err != nil {
			return nil, ErrOutputDeviceUnavailable
		}
	}
	var h *C.lr_audio_render
	var trace C.lr_audio_trace
	status := C.lr_audio_render_open(&h, (*C.uint16_t)(unsafe.Pointer(requested)), &trace)
	err := audioStatus("open render", status)
	for i, f := range trace.failures[:trace.count] {
		failure := &endpointError{stage: C.GoString(f.stage), hr: uint32(f.hr)}
		if err != nil && i == int(trace.count)-1 {
			failure.cause = err
			err = failure
		} else if logf != nil {
			logf("audio render: retrying (%v)", failure)
		}
	}
	if err != nil {
		return nil, err
	}
	f := C.lr_audio_render_format(h)
	return &renderDevice{
		renderDriver: &wasapiDriver{h, int(f.channels)},
		id:           windows.UTF16PtrToString((*uint16)(unsafe.Pointer(C.lr_audio_render_id(h)))),
		rate:         int(f.rate), channels: int(f.channels), capacity: int(f.buffer_frames),
	}, nil
}

func (d *wasapiDriver) close() { C.lr_audio_render_close(d.h) }

func (d *wasapiDriver) padding() (int, error) {
	if C.lr_audio_render_device_changed(d.h) != 0 {
		return 0, errChanged
	}
	var padding C.uint32_t
	err := audioStatus("get render padding", C.lr_audio_render_padding(d.h, &padding))
	return int(padding), err
}

func (d *wasapiDriver) write(pcm []float32, silent bool) error {
	var flag C.int
	if silent {
		flag = 1
	}
	status := C.lr_audio_render_write(d.h, ptr(pcm), C.uint32_t(len(pcm)/d.channels), flag)
	if status == C.LR_AUDIO_AGAIN {
		return errAgain
	}
	return audioStatus("write render", status)
}
