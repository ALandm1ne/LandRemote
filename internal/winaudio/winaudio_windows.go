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
	return openLegacyRender(ctx, logf, pullFrame)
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

// Keep the actual cgo types visible to the ABI tests. A Go mirror would not
// detect a cgo layout mismatch.
type nativeProgress = C.lr_audio_progress_v1
type nativeWatchSample = C.lr_audio_watch_sample_v1
type nativeHeartbeat = C.lr_audio_heartbeat_v1
type nativeError = C.lr_audio_error_v1

func defaultNotification(flow, role uint32) (capture bool, renderBit int) {
	return C.lr_audio_capture_default(C.uint32_t(flow), C.uint32_t(role)) != 0,
		int(C.lr_audio_render_default_bit(C.uint32_t(flow), C.uint32_t(role)))
}

type wasapiControl struct{ h *C.lr_audio_control_v1 }

func newRenderControl() (renderControl, error) {
	var h *C.lr_audio_control_v1
	if err := audioStatus("create control", C.lr_audio_control_create_v1(&h)); err != nil {
		return nil, err
	}
	return &wasapiControl{h}, nil
}

func nativeFlag(b bool) C.uint32_t {
	if b {
		return 1
	}
	return 0
}

func (c *wasapiControl) publish(revision uint64, closing bool) {
	C.lr_audio_control_publish_v1(c.h, C.uint64_t(revision), nativeFlag(closing))
}

func (c *wasapiControl) allows(revision uint64) bool {
	return C.lr_audio_control_allows_v1(c.h, C.uint64_t(revision)) != 0
}

func (c *wasapiControl) heartbeat() (uint64, uint32) {
	var beat nativeHeartbeat
	C.lr_audio_control_heartbeat_v1(c.h, &beat)
	return uint64(beat.call_seq), uint32(beat.stage)
}

func (c *wasapiControl) destroy() { C.lr_audio_control_destroy_v1(c.h) }

func renderStatus(result C.int, detail nativeError) error {
	if result == C.LR_AUDIO_OK {
		return nil
	}
	var cause error
	switch {
	case detail.detail == C.LR_TARGET_INACTIVE || detail.detail == C.LR_WRONG_DATAFLOW:
		cause = ErrOutputDeviceUnavailable
	case result == C.LR_AUDIO_DEVICE_INVALIDATED:
		cause = errChanged
	case detail.detail == C.LR_BUFFER_TOO_LARGE || detail.detail == C.LR_BUFFER_ERROR || detail.detail == C.LR_WRITE_REJECTED:
		cause = errWriteRejected
	case result == C.LR_AUDIO_AGAIN:
		cause = errAgain
	case detail.stage == 5 && detail.hr == 0x80070057: // GetDevice rejected a malformed ID
		cause = ErrOutputDeviceUnavailable
	}
	return &endpointError{stage: C.GoString(C.lr_audio_stage_name_v1(detail.stage)), hr: uint32(detail.hr), cause: cause}
}

// The watch and every client prepared through it are confined to the same
// locked goroutine, including on partial opens and close failures.
type wasapiWatch struct {
	h       *C.lr_audio_watch
	control *wasapiControl
}

func (c *wasapiControl) openWatch() (renderWatch, error) {
	var h *C.lr_audio_watch
	var detail nativeError
	result := C.lr_audio_watch_open_v1(c.h, &h, &detail)
	if err := renderStatus(result, detail); err != nil {
		return nil, err
	}
	return &wasapiWatch{h, c}, nil
}

func (w *wasapiWatch) poll() (uint64, uint32, error) {
	var sample nativeWatchSample
	var detail nativeError
	result := C.lr_audio_watch_poll_v1(w.h, &sample, &detail)
	return uint64(sample.sequence), uint32(sample.dirty_mask), renderStatus(result, detail)
}

func endpointID(id string) (*C.uint16_t, error) {
	if id == "" {
		return nil, nil
	}
	requested, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, ErrOutputDeviceUnavailable
	}
	return (*C.uint16_t)(unsafe.Pointer(requested)), nil
}

func (w *wasapiWatch) resolve(id string) (string, error) {
	requested, err := endpointID(id)
	if err != nil {
		return "", err
	}
	var resolved *C.uint16_t
	var state C.uint32_t
	var detail nativeError
	result := C.lr_audio_watch_resolve_v1(w.h, 0, requested, &resolved, &state, &detail)
	if err := renderStatus(result, detail); err != nil {
		return "", err
	}
	active := windows.UTF16PtrToString((*uint16)(unsafe.Pointer(resolved)))
	if state != 1 || active == "" || (id != "" && active != id) {
		return "", ErrOutputDeviceUnavailable
	}
	return active, nil
}

func (w *wasapiWatch) close() error {
	var detail nativeError
	result := C.lr_audio_watch_close_v1(w.h, &detail)
	return renderStatus(result, detail)
}

func (w *wasapiWatch) prepare(id string) (*renderDevice, error) {
	requested, err := endpointID(id)
	if err != nil || requested == nil {
		return nil, ErrOutputDeviceUnavailable
	}
	var h *C.lr_audio_render
	var trace C.lr_audio_trace
	var detail nativeError
	result := C.lr_audio_render_prepare_v1(w.control.h, &h, requested, &trace, &detail)
	if err := renderStatus(result, detail); err != nil {
		return nil, err
	}
	f := C.lr_audio_render_format(h)
	return &renderDevice{
		renderDriver: &wasapiDriver{h, int(f.channels), uint32(f.rate)},
		id:           windows.UTF16PtrToString((*uint16)(unsafe.Pointer(C.lr_audio_render_id(h)))),
		rate:         int(f.rate), channels: int(f.channels), capacity: int(f.buffer_frames),
	}, nil
}

type wasapiDriver struct {
	h        *C.lr_audio_render
	channels int
	rate     uint32
}

func (d *wasapiDriver) prime(frames int) error {
	var detail nativeError
	result := C.lr_audio_render_prime_v1(d.h, C.uint32_t(frames), &detail)
	return renderStatus(result, detail)
}

func (d *wasapiDriver) start() error {
	var detail nativeError
	result := C.lr_audio_render_start_v1(d.h, &detail)
	return renderStatus(result, detail)
}

func (d *wasapiDriver) close() error {
	var detail nativeError
	result := C.lr_audio_render_close_v1(d.h, 1, &detail)
	return renderStatus(result, detail)
}

func (d *wasapiDriver) probe(queryClock bool) (progressSample, error) {
	var p nativeProgress
	var detail nativeError
	result := C.lr_audio_render_probe_v1(d.h, nativeFlag(queryClock), &p, &detail)
	if err := renderStatus(result, detail); err != nil {
		return progressSample{}, err
	}
	return progressSample{
		Rate: d.rate, Submitted: uint64(p.submitted_frames),
		Capacity: uint32(p.capacity_frames), Padding: uint32(p.padding_frames), PaddingValid: p.flags&C.LR_PADDING_VALID != 0,
		ClockPosition: uint64(p.position), ClockFrequency: uint64(p.frequency), ClockValid: p.flags&C.LR_CLOCK_VALID != 0, ClockHR: uint32(p.clock_hr),
	}, nil
}

func (d *wasapiDriver) write(pcm []float32, silent bool, expected uint64) (uint32, error) {
	var flags C.uint32_t
	var detail nativeError
	result := C.lr_audio_render_write_v1(d.h, ptr(pcm), C.uint32_t(len(pcm)/d.channels), nativeFlag(silent), C.uint64_t(expected), &flags, &detail)
	return uint32(flags), renderStatus(result, detail)
}
