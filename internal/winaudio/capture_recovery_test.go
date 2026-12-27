package winaudio

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"landremote/internal/audio"
)

type testCaptureSource struct {
	f             captureFormat
	onStart       func() error
	readErr       error
	onRead        func([]float32) (capturePacket, error)
	onWait        func(time.Duration) error
	reads, closes int
}

func (d *testCaptureSource) format() captureFormat { return d.f }
func (d *testCaptureSource) start() error {
	if d.onStart != nil {
		return d.onStart()
	}
	return nil
}
func (d *testCaptureSource) read(p []float32) (capturePacket, error) {
	d.reads++
	if d.onRead != nil {
		return d.onRead(p)
	}
	return capturePacket{}, d.readErr
}
func (d *testCaptureSource) wait(_ context.Context, delay time.Duration) error {
	return d.onWait(delay)
}
func (d *testCaptureSource) close() { d.closes++ }

func testProcessConfig() CaptureConfig {
	return CaptureConfig{
		Backend: CaptureBackendProcessLoopback,
		Hooks: CaptureHooks{
			AuthorizeStart:     func() error { return nil },
			EnterStart:         func() (func(), bool) { return func() {}, true },
			ValidateAfterStart: func() error { return nil },
			CheckActive:        func() error { return nil },
			OnSamples:          func([]float32, bool) error { return nil },
		},
	}
}

func TestProcessStartRevoked(t *testing.T) {
	for _, at := range []string{"authorize", "enter", "start", "after"} {
		t.Run(at, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			record := func(step string) { calls = append(calls, step) }
			cfg := testProcessConfig()
			cfg.Hooks.AuthorizeStart = func() error {
				record("authorize")
				if at == "authorize" {
					return errCaptureRevoked
				}
				return nil
			}
			cfg.Hooks.EnterStart = func() (func(), bool) {
				record("enter")
				return func() { record("leave") }, at != "enter"
			}
			cfg.Hooks.ValidateAfterStart = func() error {
				record("validate")
				if at == "after" {
					return errCaptureRevoked
				}
				return nil
			}
			cfg.Hooks.OnSamples = func([]float32, bool) error { t.Fatal("post-revoke audio"); return nil }
			cfg.Hooks.OnGap = func(uint64) error { t.Fatal("post-revoke gap"); return nil }
			d := &testCaptureSource{f: captureFormat{48000, 2, 960, audio.StereoFLFR}}
			d.onStart = func() error {
				record("start")
				if at == "start" {
					cancel()
				}
				return nil
			}
			s, err := newCaptureSession(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			err = s.run(func(func() error) (captureSource, error) { return d, nil })
			want := []string{"authorize", "enter", "start", "leave", "validate"}
			cause := errCaptureRevoked
			switch at {
			case "authorize":
				want = want[:1]
			case "enter":
				want = want[:2]
			case "start":
				cause = context.Canceled
			}
			if !errors.Is(err, cause) || !slices.Equal(calls, want) || d.reads != 0 || d.closes != 1 || s.stats != (CaptureStats{}) {
				t.Fatalf("err=%v calls=%v reads=%d closes=%d stats=%+v", err, calls, d.reads, d.closes, s.stats)
			}
		})
	}
}

func TestCaptureRecoverySameBackend(t *testing.T) {
	now := time.Unix(100, 0)
	for _, backend := range []CaptureBackend{CaptureBackendEndpoint, CaptureBackendProcessLoopback} {
		r := captureRecovery{backend: backend}
		for attempt := 1; attempt <= 3; attempt++ {
			delay, ok := r.retry(now, errChanged)
			if ok != (attempt < 3) || (ok && backend == CaptureBackendEndpoint && delay != 500*time.Millisecond) {
				t.Fatalf("initial backend=%d attempt=%d delay=%v retry=%v", backend, attempt, delay, ok)
			}
		}
		for _, err := range []error{context.Canceled, errCaptureRevoked, errCaptureBounds, ErrProcessLoopbackUnavailable} {
			if _, ok := (&captureRecovery{backend: backend}).retry(now, err); ok {
				t.Fatalf("retry after %v", err)
			}
		}
		r.started(now)
		failAt := now.Add(time.Second)
		for _, ms := range []int{250, 500, 1000, 2000, 5000, 5000} {
			delay, ok := r.retry(failAt, errChanged)
			if backend == CaptureBackendEndpoint {
				ms = 500
			}
			if !ok || delay != time.Duration(ms)*time.Millisecond {
				t.Fatalf("backend %d backoff %v retry=%v", backend, delay, ok)
			}
			failAt = failAt.Add(delay)
			r.started(failAt)
		}
		if _, ok := r.retry(now.Add(31*time.Second), errChanged); ok {
			t.Fatal("flapping client extended deadline")
		}
		r.started(failAt)
		if _, ok := r.retry(failAt.Add(30*time.Second), errChanged); !ok || r.failures != 1 {
			t.Fatal("healthy interval did not reset backoff")
		}
	}

	// A successful restart must keep the epoch's deadline and arm only
	// the original opener. The second Start fails closed on policy loss.
	cfg := testProcessConfig()
	var samples, starts, opens int
	cfg.Hooks.OnSamples = func(_ []float32, silent bool) error {
		if !silent {
			t.Fatal("unexpected signal in backoff")
		}
		samples++
		return nil
	}
	cfg.Hooks.AuthorizeStart = func() error {
		starts++
		if starts == 2 {
			return errCaptureRevoked
		}
		return nil
	}
	s, err := newCaptureSession(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := &testCaptureSource{f: captureFormat{48000, 2, 960, audio.StereoFLFR}, readErr: errChanged}
	err = s.run(func(check func() error) (captureSource, error) {
		opens++
		if opens > 2 || d.closes != opens-1 {
			t.Fatal("overlapping or unexpected open")
		}
		return d, nil
	})
	if !errors.Is(err, errCaptureRevoked) || d.reads != 1 || d.closes != 2 || starts != 2 || samples == 0 || s.stats.ProcessOpens != 1 || s.stats.EndpointOpens != 0 {
		t.Fatalf("err=%v device=%+v starts=%d stats=%+v", err, d, starts, s.stats)
	}
}

func TestCaptureWaitAndDrainCancellation(t *testing.T) {
	for _, duringRead := range []bool{true, false} {
		cfg := testProcessConfig()
		active := true
		cfg.Hooks.CheckActive = func() error {
			if !active {
				return errCaptureRevoked
			}
			return nil
		}
		d := &testCaptureSource{f: captureFormat{48000, 2, 960, audio.StereoFLFR}}
		d.onRead = func(raw []float32) (capturePacket, error) {
			if !duringRead {
				return capturePacket{}, errAgain
			}
			if d.reads >= 33 {
				active = false
			}
			return capturePacket{frames: 1, devicePosition: uint64(d.reads), qpc100ns: uint64(200 * d.reads)}, nil
		}
		d.onWait = func(delay time.Duration) error {
			if delay < 0 || delay > 20*time.Millisecond {
				t.Fatal(delay)
			}
			active = false
			return errCaptureWaitTimeout
		}
		s, err := newCaptureSession(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		err = s.run(func(func() error) (captureSource, error) { return d, nil })
		if !errors.Is(err, errCaptureRevoked) || d.closes != 1 || s.clock.dsp != nil ||
			(duringRead && d.reads != 33) || (!duringRead && (d.reads != 1 || s.stats.WaitTimeouts != 1)) {
			t.Fatalf("duringRead=%t err=%v reads=%d stats=%+v", duringRead, err, d.reads, s.stats)
		}
	}
}

func TestCaptureInitialBudgetAndCancellation(t *testing.T) {
	cfg := testProcessConfig()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := newCaptureSession(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	err = s.run(func(func() error) (captureSource, error) {
		attempts++
		if attempts > 3 {
			t.Fatal("initial open retried too often")
		}
		return nil, errActivationTimeout
	})
	if !errors.Is(err, errActivationTimeout) || attempts != 3 || s.stats != (CaptureStats{}) {
		t.Fatal(attempts, s.stats, err)
	}
	cancel()
	if err := s.backoff(time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCaptureCapacityAndAdmission(t *testing.T) {
	for _, tc := range []struct {
		rate, channels, n int
		ok                bool
	}{
		{8000, 1, 16000, true}, {384000, 1, 768000, true}, {384000, 32, 131072, true},
		{384000, 32, 131073, false}, {384000, 1, 768001, false}, {7999, 1, 1, false},
		{384001, 1, 1, false}, {48000, 0, 1, false}, {48000, 33, 1, false}, {48000, 2, 0, false},
	} {
		n, err := captureBufferSize(captureFormat{rate: tc.rate, channels: tc.channels, capacity: tc.n})
		if (err == nil) != tc.ok || (tc.ok && n != tc.channels*tc.n) {
			t.Fatal(tc, n, err)
		}
	}
	cfg := testProcessConfig()
	cfg.OnFrame = cfg.Hooks.OnSamples
	if _, err := newCaptureSession(t.Context(), cfg); err == nil {
		t.Fatal("ambiguous callbacks accepted")
	}
	cfg.OnFrame = nil
	cfg.Hooks.EnterStart = nil
	if _, err := newCaptureSession(t.Context(), cfg); !errors.Is(err, errCaptureRevoked) {
		t.Fatal("process accepted incomplete gate")
	}
	if !processLoopbackAvailable {
		if _, err := cfg.Run(t.Context()); !errors.Is(err, ErrProcessLoopbackUnavailable) {
			t.Fatal(err)
		}
	}
	if !Available {
		if err := RunLoopbackCapture(t.Context(), nil, nil); !errors.Is(err, ErrCaptureUnavailable) || errors.Is(err, ErrProcessLoopbackUnavailable) {
			t.Fatal(err)
		}
	}
}
