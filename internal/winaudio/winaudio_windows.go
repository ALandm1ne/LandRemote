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
		format := newFormatV2()
		if err := audioStatus("capture format", C.lr_audio_capture_get_format_v2(h, &format)); err != nil {
			return err
		}
		f, err := parseStreamFormat(format)
		if err != nil {
			return err
		}
		opened(f.rate, f.channels)
		return capturePackets(ctx, h, f, onFrame)
	})
}

// captureDSP owns one continuous segment. A trusted idle boundary drains the
// filter once. Cancellation, device invalidation and untrusted gaps discard it.
type captureDSP struct {
	format              streamFormat
	resampler           audio.Resampler
	acc                 audio.FrameAccumulator
	converted           [audio.FrameFloats]float32
	zeros               []float32
	emit                func([]float32) error
	idle, positionValid bool
	nextPosition        uint64
}

func newCaptureDSP(f streamFormat, emit func([]float32) error) (*captureDSP, error) {
	r, err := audio.NewResampler(audio.ResampleConfig{
		SrcRate: f.rate, SrcLayout: f.layout, DstRate: audio.SampleRate, DstLayout: audio.StereoFLFR,
	})
	if err != nil {
		return nil, err
	}
	return &captureDSP{format: f, resampler: r, emit: emit, idle: true,
		zeros: make([]float32, int(uint64(f.rate/50)*uint64(f.channels)))}, nil
}

func (d *captureDSP) discard() {
	d.resampler.Reset()
	d.acc = audio.FrameAccumulator{}
	clear(d.converted[:])
	d.idle, d.positionValid, d.nextPosition = true, false, 0
}

func (d *captureDSP) push(frames int) error {
	return d.acc.Push(d.converted[:frames*audio.Channels], d.emit)
}

func (d *captureDSP) convert(src []float32) error {
	// Limit both sides of each DSP invocation to 20 ms. If dst filled,
	// drain any remaining ready output even after accepting the last input.
	for {
		part := src[:min(len(src), len(d.zeros))]
		result, err := d.resampler.Process(part, d.converted[:])
		if err != nil {
			return err
		}
		if err := d.push(result.ProducedFrames); err != nil {
			return err
		}
		src = src[result.AcceptedFrames*d.format.channels:]
		if len(src) == 0 && result.ProducedFrames < audio.FrameSamples {
			return nil
		}
		if result.AcceptedFrames == 0 && result.ProducedFrames == 0 {
			return errors.New("audio: capture conversion stalled")
		}
	}
}

func (d *captureDSP) drain() (int, error) {
	total := d.acc.PendingFrames()
	for {
		result, err := d.resampler.Flush(d.converted[:])
		if err != nil {
			return 0, err
		}
		if result.ProducedFrames == 0 {
			d.resampler.Reset()
			return total / audio.FrameSamples, nil
		}
		total += result.ProducedFrames
		if err := d.push(result.ProducedFrames); err != nil {
			return 0, err
		}
	}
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

// Return the number of complete 20 ms deadlines consumed by this idle tick.
func (d *captureDSP) idleTick() (int, error) {
	frames := 0
	if !d.idle {
		var err error
		frames, err = d.drain()
		if err != nil {
			return 0, err
		}
		d.idle, d.positionValid = true, false
	}
	if d.acc.PendingFrames() != 0 || frames == 0 {
		return frames + 1, d.acc.PadSilence(d.emit)
	}
	return frames, nil
}

func capturePackets(ctx context.Context, h *C.lr_audio_capture, f streamFormat, onFrame func([]float32, bool) error) error {
	d, err := newCaptureDSP(f, func(frame []float32) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return onFrame(frame, audio.IsExactSilence(frame))
	})
	if err != nil {
		return err
	}
	defer d.discard()
	raw := make([]float32, int(uint64(f.capacity)*uint64(f.channels)))
	defer clear(raw)
	var clock idleClock
	clock.packet(time.Now())
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var n C.uint32_t
	var info nativeCaptureInfoV2
	for ctx.Err() == nil {
		if C.lr_audio_capture_device_changed(h) != 0 {
			return errChanged
		}
		info = nativeCaptureInfoV2{size: C.uint32_t(unsafe.Sizeof(info))}
		status := C.lr_audio_capture_read_v2(h, ptr(raw), C.uint32_t(f.capacity), &n, &info)
		if status != C.LR_AUDIO_AGAIN {
			if err := audioStatus("read loopback", status); err != nil {
				return err
			}
			if n == 0 || uint64(n) > uint64(f.capacity) || info.flags&^7 != 0 {
				return errStreamFormat
			}
			clock.packet(time.Now())
			if err := d.packet(raw[:int(uint64(n)*uint64(f.channels))], info); err != nil {
				return err
			}
			continue // drain all ready packets before sleeping
		}
		now := time.Now()
		for clock.due(now) && ctx.Err() == nil {
			frames, err := d.idleTick()
			if err != nil {
				return err
			}
			clock.next = clock.next.Add(time.Duration(frames-1) * audio.FrameDuration)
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
