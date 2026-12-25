package winaudio

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/audio"
)

// The mock is driven either synchronously by tick or exclusively by the
// render goroutine. No playback test opens a hardware endpoint.
type mockOutput struct {
	paddingErr, writeErr error
	closed, queued       int
	samples              []float32
	silent               bool
}

func (m *mockOutput) device(id string, rate, channels, capacity int) *renderDevice {
	return &renderDevice{m, id, rate, channels, capacity}
}
func (m *mockOutput) padding() (int, error) {
	n := m.queued
	if n > 0 {
		m.queued--
	}
	return n, m.paddingErr
}
func (m *mockOutput) write(pcm []float32, silent bool) error {
	if m.writeErr == nil {
		m.samples = append(m.samples, pcm...)
		m.silent = silent
	}
	return m.writeErr
}
func (m *mockOutput) close() { m.closed++ }

func TestSetOutputDevice(t *testing.T) {
	var first, headset, replacement mockOutput
	var attempts []string
	permanent := errors.New("unsupported mix format")
	open := func(id string) (*renderDevice, error) {
		attempts = append(attempts, id)
		switch id {
		case "":
			if len(attempts) == 1 {
				return first.device("speakers", 48000, 2, 3840), nil
			}
			return replacement.device("monitor", 96000, 6, 7680), nil
		case "headset":
			if first.closed != 0 {
				return nil, errors.New("old device closed before candidate opened")
			}
			return headset.device(id, 44100, 1, 3528), nil
		case "invalid-format":
			return nil, permanent
		}
		return nil, errChanged
	}
	s, err := startRender(t.Context(), nil, func([]float32) bool { return false }, open)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	s.SetJitterBuffer(j)
	s.SetMuted(true)
	for _, id := range []string{"missing", "headset\x00hidden", "\xff"} {
		if err := s.SetOutputDevice(id); !errors.Is(err, ErrOutputDeviceUnavailable) {
			t.Fatalf("invalid selection: %v", err)
		}
	}
	if err := s.SetOutputDevice("invalid-format"); !errors.Is(err, permanent) {
		t.Fatal(err)
	}
	if s.Telemetry().ActiveDeviceID != "speakers" || s.Stats().DeviceOpens != 1 {
		t.Fatal("failed selection displaced the previous client")
	}
	for range 2 {
		if err := s.SetOutputDevice("headset"); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.Telemetry(); got.ActiveDeviceID != "headset" || got.DeviceSwitches != 1 || got.TargetMs != 60 {
		t.Fatal(got)
	}
	j.Reset()
	if err := s.SetOutputDevice(""); err != nil {
		t.Fatal(err)
	}
	s.SetJitterBuffer(nil)
	if got := s.Telemetry(); !s.Muted() || got.ActiveDeviceID != "monitor" || got.TargetMs != 0 || got.DeviceSwitches != 2 || got.DeviceFallbacks != 0 {
		t.Fatal(got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(attempts, []string{"", "missing", "invalid-format", "headset", ""}) || s.Stats().DeviceOpens != 3 {
		t.Fatal(attempts, s.Stats())
	}
	if first.closed != 1 || headset.closed != 1 || replacement.closed != 1 || s.Telemetry().ActiveDeviceID != "" {
		t.Fatal("unbalanced device lifetime")
	}
	if err := s.SetOutputDevice("headset"); !errors.Is(err, ErrRenderClosed) {
		t.Fatal(err)
	}
}

func TestInvalidationFallsBackOnce(t *testing.T) {
	for _, failure := range []string{"padding", "write"} {
		t.Run(failure, func(t *testing.T) {
			var pinned, fallback, changed mockOutput
			// The WASAPI adapter maps AUDCLNT_E_DEVICE_INVALIDATED to errChanged.
			if failure == "padding" {
				pinned.paddingErr = errChanged
			} else {
				pinned.writeErr = errChanged
			}
			defaults := 0
			p := renderSession{sink: new(RenderSink), open: func(id string) (*renderDevice, error) {
				if id == "USB" {
					return pinned.device(id, 48000, 2, 3840), nil
				}
				if id != "" {
					t.Fatal("retry remained pinned")
				}
				defaults++
				switch defaults {
				case 1, 2:
					return nil, errChanged // no default during unplug
				case 3:
					return fallback.device("default", 44100, 1, 3528), nil
				}
				return changed.device("new default", 48000, 2, 3840), nil
			}, pullFrame: func(dst []float32) bool {
				for i := range dst {
					dst[i] = .25 // caller's volume-adjusted PCM
				}
				return true
			}}
			defer p.disconnect()
			if err := p.selectDevice("USB"); err != nil {
				t.Fatal(err)
			}
			tick := func() {
				t.Helper()
				if err := p.tick(); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				tick()
				if s := p.sink.Telemetry(); s.ActiveDeviceID != "" || s.DeviceFallbacks != 1 || s.DeviceSwitches != 0 || pinned.closed != 1 {
					t.Fatal(s)
				}
			}
			tick() // a default becomes available
			tick() // play the pending frame once, in the new format
			if s := p.sink.Telemetry(); s.DeviceSwitches != 1 || s.ActiveDeviceID != "default" || s.DeviceFallbacks != 1 {
				t.Fatal(s)
			}
			if len(fallback.samples) != 882 || fallback.samples[0] != .25 || fallback.silent || p.sink.Stats().FramesPulled != 1 {
				t.Fatal("lost volume, pending frame or format negotiation")
			}
			fallback.paddingErr = errChanged
			p.sink.SetMuted(true)
			tick()
			tick()
			if s := p.sink.Telemetry(); s.ActiveDeviceID != "new default" || s.DeviceSwitches != 2 || s.DeviceFallbacks != 1 || !changed.silent || fallback.closed != 1 {
				t.Fatal(s)
			}
		})
	}
}

func TestSwitchReusesOnlyUnwrittenTail(t *testing.T) {
	var a, b mockOutput
	p := renderSession{sink: new(RenderSink), open: func(id string) (*renderDevice, error) {
		if id == "" {
			return a.device("A", 48000, 2, 480), nil
		}
		return b.device("B", 24000, 1, 480), nil
	}, pullFrame: func(dst []float32) bool {
		for i := range dst {
			dst[i] = float32(i/2) / 1024
		}
		return true
	}}
	defer p.disconnect()
	if err := p.selectDevice(""); err != nil {
		t.Fatal(err)
	}
	if err := p.tick(); err != nil {
		t.Fatal(err)
	}
	a.writeErr = errAgain
	if err := p.tick(); err != nil {
		t.Fatal(err)
	}
	a.queued = 2
	if err := p.selectDevice("B"); err != nil {
		t.Fatal(err)
	}
	if a.queued != 0 || a.closed != 1 {
		t.Fatal("old client stopped before draining")
	}
	if err := p.tick(); err != nil {
		t.Fatal(err)
	}
	if len(a.samples) != 960 || len(b.samples) != 240 || p.sink.Stats().FramesPulled != 1 {
		t.Fatal(len(a.samples), len(b.samples), p.sink.Stats())
	}
	for i, sample := range b.samples {
		if sample != float32(480+2*i)/1024 {
			t.Fatalf("tail at %d: %g", i, sample)
		}
	}
}

func TestBoundQueueAdjustsRenderRate(t *testing.T) {
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	var output mockOutput
	p := renderSession{sink: new(RenderSink), open: func(string) (*renderDevice, error) {
		return output.device("default", 48000, 2, 3840), nil
	}, pullFrame: func(dst []float32) bool {
		_, action := j.Pop()
		return action == audio.PopDecode
	}}
	p.sink.SetJitterBuffer(j)
	defer p.disconnect()
	if err := p.selectDevice(""); err != nil {
		t.Fatal(err)
	}
	for i := range 108 {
		j.Push(audio.Packet{Seq: uint16(i), Payload: []byte{0xf8, 0xff, 0xfe}})
		if i >= 8 {
			if err := p.tick(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s := p.sink.Telemetry(); s.DriftPPM <= 0 || s.BufferedMs != 160 || s.OverflowDrops != 0 || s.ActiveDeviceID != "default" {
		t.Fatal(s)
	}
	if n := len(output.samples); n >= 100*audio.FrameFloats || n < 99*audio.FrameFloats || p.sink.Stats().FramesPulled != 100 {
		t.Fatalf("drift correction submitted %d samples", n)
	}
}

func TestDefaultMissingAndPermanentFailure(t *testing.T) {
	var explicit mockOutput
	stop := errors.New("permanent write failure")
	explicit.writeErr = stop
	open := func(id string) (*renderDevice, error) {
		if id == "" {
			return nil, errChanged
		}
		return explicit.device(id, 48000, 2, 3840), nil
	}
	s, err := startRender(t.Context(), nil, func([]float32) bool { return false }, open)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetOutputDevice("available"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("renderer stalled")
	}
	if err := s.Close(); !errors.Is(err, stop) || explicit.closed != 1 || s.Telemetry().DeviceFallbacks != 0 {
		t.Fatal(err)
	}
}

func TestConcurrentSelectionTelemetryAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var opened atomic.Int32
	s, err := startRender(ctx, nil, func([]float32) bool { return false }, func(id string) (*renderDevice, error) {
		if id == "" {
			id = "default"
		}
		opened.Add(1)
		return new(mockOutput).device(id, 48000, 2, 3840), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	var wg sync.WaitGroup
	for _, id := range []string{"", "USB", "wireless"} {
		wg.Go(func() {
			for i := range 100 {
				s.SetMuted(i%2 == 0)
				s.SetJitterBuffer(j)
				_ = s.Telemetry()
				err := s.SetOutputDevice(id)
				if errors.Is(err, ErrRenderClosed) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				if i == 25 {
					cancel()
				}
			}
		})
	}
	wg.Wait()
	if err := s.Close(); err != nil || s.Stats().DeviceOpens != uint64(opened.Load()) {
		t.Fatal(err, s.Stats())
	}
}

func TestOutputDeviceUnavailableBuild(t *testing.T) {
	if Available {
		return
	}
	if devices, err := ListOutputDevices(); devices != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal(devices, err)
	}
	if err := new(RenderSink).SetOutputDevice(""); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestOutputFailureKeepsDiagnosticAndRoute(t *testing.T) {
	var original, replacement mockOutput
	attempts := 0
	open := func(id string) (*renderDevice, error) {
		if id == "" {
			return original.device("bt", 48000, 2, 3840), nil
		}
		attempts++
		if attempts == 1 {
			return nil, &endpointError{"initialize", 0x8889000a, errChanged}
		}
		if original.closed != 0 {
			return nil, errors.New("closed before candidate opened")
		}
		return replacement.device(id, 48000, 2, 3840), nil
	}
	s, err := startRender(t.Context(), nil, func([]float32) bool { return false }, open)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.SetOutputDevice("private")
	if !errors.Is(err, ErrOutputDeviceUnavailable) || OutputDiagnostic(err) != "stage=initialize HRESULT=0x8889000A" || s.Telemetry().ActiveDeviceID != "bt" {
		t.Fatal(err)
	}
	if err = s.SetOutputDevice("private"); err != nil || s.Telemetry().ActiveDeviceID != "private" {
		t.Fatal(err)
	}
}

func TestDefaultFailureDiagnosticOnce(t *testing.T) {
	count := 0
	p := renderSession{open: func(string) (*renderDevice, error) {
		return nil, &endpointError{"select_device", 0x80070490, errChanged}
	},
		logf: func(format string, args ...any) {
			count++
			if format != "audio render: default unavailable (%v)" || OutputDiagnostic(args[0].(error)) != "stage=select_device HRESULT=0x80070490" {
				t.Fatal("lost default error")
			}
		}}
	for range 3 {
		if err := p.openDefault(); err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatal("repeated diagnostic", count)
	}
}
