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

func runCapture(ctx context.Context, cfg CaptureConfig) (CaptureStats, error) {
	var open captureOpener
	switch cfg.Backend {
	case CaptureBackendEndpoint:
		open = openEndpointCapture
	case CaptureBackendProcessLoopback:
		if !processLoopbackAvailable {
			return CaptureStats{}, ErrProcessLoopbackUnavailable
		}
		open = openProcessLoopback
	default:
		return CaptureStats{}, errors.New("audio capture: unknown backend")
	}
	session, err := newCaptureSession(ctx, cfg)
	if err != nil {
		return CaptureStats{}, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	session.qpc = func() uint64 { return uint64(C.lr_audio_capture_qpc_100ns()) }
	err = session.run(open)
	return session.stats, err
}

// lr_capture_packet has a frame count, while the v2 informational structure
// starts with a size field. Neither ABI is a view of the other.
type nativeCapturePacket = C.lr_capture_packet
type nativeCaptureError = C.lr_capture_error

func captureStatus(status C.int, detail nativeCaptureError) error {
	var cause error
	switch status {
	case C.LR_AUDIO_OK:
		return nil
	case C.LR_AUDIO_AGAIN:
		return errAgain
	case C.LR_AUDIO_DEVICE_INVALIDATED:
		cause = errChanged
	case C.LR_AUDIO_ACCESS_DENIED:
		cause = errCaptureRevoked
	case C.LR_AUDIO_UNSUPPORTED:
		cause = ErrProcessLoopbackUnavailable
	default:
		cause = fmt.Errorf("native status %d", status)
	}
	return fmt.Errorf("audio capture stage=%d HRESULT=0x%08x: %w", detail.stage, detail.hr, cause)
}

func captureResult(status C.int, pkt nativeCapturePacket, detail nativeCaptureError) (capturePacket, error) {
	if err := captureStatus(status, detail); err != nil {
		return capturePacket{}, err
	}
	return capturePacket{int(pkt.frames), uint32(pkt.flags), uint64(pkt.device_position), uint64(pkt.qpc_100ns)}, nil
}

type endpointCapture struct {
	h *C.lr_audio_capture
	f captureFormat
}

func openEndpointCapture(_ func() error) (captureSource, error) {
	var h *C.lr_audio_capture
	var detail nativeCaptureError
	result := C.lr_audio_capture_prepare(&h, &detail)
	if err := captureStatus(result, detail); err != nil {
		return nil, err
	}
	format := newFormatV2()
	if err := audioStatus("capture format", C.lr_audio_capture_get_format_v2(h, &format)); err != nil {
		C.lr_audio_capture_close(h)
		return nil, err
	}
	f, err := parseStreamFormat(format)
	if err != nil {
		C.lr_audio_capture_close(h)
		return nil, err
	}
	return &endpointCapture{h, captureFormat(f)}, nil
}

func (d *endpointCapture) format() captureFormat { return d.f }

func (d *endpointCapture) start() error {
	var detail nativeCaptureError
	result := C.lr_audio_capture_start(d.h, &detail)
	return captureStatus(result, detail)
}

func (d *endpointCapture) read(raw []float32) (capturePacket, error) {
	if C.lr_audio_capture_device_changed(d.h) != 0 {
		return capturePacket{}, errChanged
	}
	var detail nativeCaptureError
	var pkt nativeCapturePacket
	result := C.lr_audio_capture_read_ex(d.h, ptr(raw), C.uint32_t(len(raw)/d.f.channels), &pkt, &detail)
	return captureResult(result, pkt, detail)
}

func (d *endpointCapture) wait(ctx context.Context, limit time.Duration) error {
	return waitCapture(ctx, min(limit, pollInterval))
}

func (d *endpointCapture) close() {
	C.lr_audio_capture_close(d.h)
	d.h = nil
}

func newCaptureDSP(f streamFormat, emit func([]float32) error) (*captureDSP, error) {
	return newClockDSP(captureFormat(f), emit)
}

func (d *captureDSP) packet(src []float32, info nativeCaptureInfoV2) error {
	position := uint64(info.device_position)
	valid := info.flags&C.LR_CAPTURE_TIMESTAMP_ERROR == 0
	if !d.idle && info.flags&C.LR_CAPTURE_DISCONTINUITY != 0 {
		// A short, measured device gap belongs to the local source clock.
		// Treat unknown or longer gaps as a fresh segment.
		if valid && d.positionValid && position >= d.nextPosition && position-d.nextPosition <= uint64(d.format.rate/25) {
			if _, err := d.drain(); err != nil {
				return err
			}
			missing := int(position-d.nextPosition) * d.format.channels
			for missing > 0 {
				n := min(missing, len(d.zeros))
				if err := d.convert(d.zeros[:n]); err != nil {
					return err
				}
				missing -= n
			}
		} else {
			d.discard()
		}
	}
	d.idle = false
	d.nextPosition = position + uint64(len(src)/d.format.channels)
	d.positionValid = valid && d.nextPosition >= position
	return d.convert(src)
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
	driver := &wasapiDriver{h: h, mix: newFormatV2()}
	format := newFormatV2()
	if err := audioStatus("render format", C.lr_audio_render_get_format_v2(h, &format)); err != nil {
		return nil, errors.Join(err, driver.close())
	}
	if err := audioStatus("render mix format", C.lr_audio_render_get_mix_format_v2(h, &driver.mix)); err != nil {
		return nil, errors.Join(err, driver.close())
	}
	f, err := parseStreamFormat(format)
	if err != nil {
		return nil, errors.Join(err, driver.close())
	}
	driver.rate, driver.channels = uint32(f.rate), f.channels
	return &renderDevice{
		renderDriver: driver,
		id:           windows.UTF16PtrToString((*uint16)(unsafe.Pointer(C.lr_audio_render_id(h)))),
		rate:         f.rate, channels: f.channels, capacity: f.capacity, layout: f.layout,
	}, nil
}

type wasapiDriver struct {
	h        *C.lr_audio_render
	channels int
	rate     uint32
	mix      nativeFormatV2 // original shared mix, independent of the stream
}

func (d *wasapiDriver) stopReset() error {
	return audioStatus("stop/reset render", C.lr_audio_render_stop_reset(d.h))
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
