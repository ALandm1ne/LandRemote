//go:build windows && cgo && landremote_mediatest

package winaudio

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/audio"
)

func TestNativePCMConversion(t *testing.T) {
	for _, tc := range []struct {
		bytes, bits int
		input       float32
		packed      uint32
		output      float32
	}{
		{2, 16, -2, 0x8000, -1}, {2, 16, 2, 0x7fff, 32767.0 / 32768},
		{3, 24, -.25, 0xe00000, -.25}, {3, 24, .5, 0x400000, .5},
		{4, 32, -1, 0x80000000, -1}, {4, 32, 1, 0x7fffffff, 1},
		{4, 24, 1, 0x7fffff00, 8388607.0 / 8388608},
		{3, 20, -.5, 0xc00000, -.5}, {2, 16, float32(math.NaN()), 0, 0},
		{4, 24, 1.0 / 8388608, 0x100, 1.0 / 8388608},
		{3, 24, -1.0 / 8388608, 0xffffff, -1.0 / 8388608},
		{3, 24, float32(math.Inf(1)), 0, 0}, {4, 32, float32(math.Inf(-1)), 0, 0},
	} {
		packed, output := testPCM(tc.bytes, tc.bits, tc.input)
		if packed != tc.packed || output != tc.output {
			t.Errorf("%d-in-%d PCM %g: got %#x, %g; want %#x, %g", tc.bits, 8*tc.bytes, tc.input, packed, output, tc.packed, tc.output)
		}
	}
}

func TestFormatV2NativePackets(t *testing.T) {
	if step := testNativeFormatV2(); step != 0 {
		t.Fatalf("native format or packet check failed at step %d", step)
	}
}

func TestLoopbackCaptureSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var missing bool
	stop := errors.New("three frames delivered")
	frames := 0
	err := RunLoopbackCapture(ctx, func(format string, args ...any) {
		if strings.Contains(format, "unavailable") {
			missing = true
		}
	}, func(frame []float32, silent bool) error {
		if len(frame) != audio.FrameFloats || silent != audio.IsExactSilence(frame) {
			return errors.New("invalid capture frame")
		}
		frames++
		if frames == 3 {
			return stop
		}
		return nil
	})
	if missing && frames == 0 && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errChanged)) {
		t.Skip("default render endpoint unavailable for loopback")
	}
	if !errors.Is(err, stop) {
		t.Fatalf("capture delivered %d frames: %v", frames, err)
	}
}

// This exercises the capture retry helper without opening a render client.
func TestEndpointReopen(t *testing.T) {
	var attempts, opens, outages int
	stop := errors.New("finished reopened endpoint")
	logf := func(format string, _ ...any) {
		if strings.Contains(format, "opened") {
			opens++
		}
		if strings.Contains(format, "unavailable") {
			outages++
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	session, err := newCaptureSession(ctx, CaptureConfig{
		Logf:    logf,
		OnFrame: func([]float32, bool) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	err = session.run(func(func() error) (captureSource, error) {
		attempts++
		if attempts == 2 {
			return nil, errChanged
		}
		d := &testCaptureSource{f: captureFormat{48000, 2, 960, audio.StereoFLFR}, readErr: errChanged}
		if attempts > 2 {
			d.f, d.readErr = captureFormat{44100, 1, 882, audio.Mono}, stop
		}
		return d, nil
	})
	if opens != 2 || outages != 1 || err != stop {
		t.Fatalf("opens %d, outages %d, result %v", opens, outages, err)
	}
}

func TestRenderSilenceSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var unavailable atomic.Bool
	pulled := make(chan struct{}, 1)
	s, err := OpenRenderSink(ctx, func(format string, args ...any) {
		if strings.Contains(format, "unavailable") {
			unavailable.Store(true)
		}
	}, func(dst []float32) bool {
		clear(dst) // Hardware tests exclusively submit silence, including before mute.
		select {
		case pulled <- struct{}{}:
		default:
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("close: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("render close timed out")
		}
	}()
	for _, muted := range []bool{true, false} {
		s.SetMuted(muted)
		if s.Muted() != muted {
			t.Fatal("mute state")
		}
		// Wait for two pulls so one queued notification cannot satisfy the phase.
		for range 2 {
			select {
			case <-pulled:
			case <-s.done:
				if ctx.Err() == nil || !unavailable.Load() || s.Stats().DeviceOpens != 0 {
					t.Fatalf("render exited: %v", s.err)
				}
				t.Skip("default render endpoint unavailable")
			case <-ctx.Done():
				if unavailable.Load() && s.Stats().DeviceOpens == 0 {
					t.Skip("default render endpoint unavailable")
				}
				t.Fatalf("render stalled: %+v", s.Stats())
			}
		}
	}
	if stats := s.Stats(); stats.FramesPulled < 4 || stats.DeviceOpens == 0 {
		t.Fatal(stats)
	}
}

// Exercise real endpoint selection without changing the Windows default.
// Only silence is submitted. Device names and IDs stay out of the log.
func TestRenderOutputSwitchSilence(t *testing.T) {
	devices, err := ListOutputDevices()
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) == 0 {
		t.Skip("no active outputs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, err := OpenRenderSink(ctx, t.Logf, func(buf []float32) bool { clear(buf); return false })
	if err != nil {
		t.Fatal(OutputDiagnostic(err))
	}
	defer s.Close()
	if err := s.SetOutputDevice("invalid-test-endpoint"); err == nil || !strings.Contains(OutputDiagnostic(err), "stage=select_device HRESULT=0x") {
		t.Fatal("missing GetDevice diagnostic", OutputDiagnostic(err))
	}
	for i, d := range devices {
		if err := s.SetOutputDevice(d.ID); err != nil {
			t.Fatalf("output %d: %s", i, OutputDiagnostic(err))
		}
		time.Sleep(100 * time.Millisecond)
		if s.Telemetry().ActiveDeviceID != d.ID {
			t.Fatalf("output %d did not remain selected", i)
		}
		if state := s.RouteSnapshot(); state.Phase != RoutePlaying || state.ActiveID != d.ID || state.Generation == 0 {
			t.Fatalf("output %d never proved consumption, phase=%d generation=%d", i, state.Phase, state.Generation)
		}
	}
	if err := s.SetOutputDevice(""); err != nil {
		t.Fatal(OutputDiagnostic(err))
	}
	t.Logf("checked %d active outputs", len(devices))
}
