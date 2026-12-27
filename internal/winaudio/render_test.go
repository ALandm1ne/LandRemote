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

type mockControl struct {
	open          func(string) (*renderDevice, error)
	lookup        func(string) (string, error)
	revision, seq atomic.Uint64
	stopped       atomic.Bool
	stage         atomic.Uint32
	hook          func(string)
}

func (c *mockControl) hit(point string) {
	if c.hook != nil {
		c.hook(point)
	}
}
func (c *mockControl) publish(rev uint64, closing bool) {
	c.revision.Store(rev)
	if closing {
		c.stopped.Store(true)
	}
}
func (c *mockControl) heartbeat() (uint64, uint32)     { return 1, c.stage.Load() }
func (c *mockControl) openWatch() (renderWatch, error) { return c, nil }
func (c *mockControl) destroy()                        {}
func (c *mockControl) poll() (uint64, uint32, error)   { return c.seq.Load(), 0, nil }
func (c *mockControl) resolve(id string) (string, error) {
	c.hit("resolve")
	if c.lookup != nil {
		return c.lookup(id)
	}
	if id == "" {
		return "default", nil
	}
	return id, nil
}
func (c *mockControl) prepare(id string) (*renderDevice, error) {
	c.hit("prepare")
	d, err := c.open(id)
	if err == nil {
		d.renderDriver.(*mockOutput).control = c
	}
	return d, err
}
func (c *mockControl) close() error                   { c.hit("unregister"); return nil }
func (c *mockControl) create() (renderControl, error) { return c, nil }

type mockOutput struct {
	control                            *mockControl
	paddingErr, writeErr               error
	capacity, channels, closed, queued int
	submitted                          uint64
	samples                            []float32
	silent, started, frozen            bool
	writes                             atomic.Int32
}

func (m *mockOutput) device(id string, rate, channels, capacity int) *renderDevice {
	m.capacity, m.channels = capacity, channels
	layout, _ := audio.NormalizeLayout(channels, 0, false)
	if channels == 6 {
		layout = audio.Surround51Back
	}
	return &renderDevice{renderDriver: m, id: id, rate: rate, channels: channels, capacity: capacity, layout: layout}
}
func (m *mockOutput) prime(n int) error {
	m.control.hit("prime")
	m.submitted = uint64(n)
	if m.frozen {
		m.queued = n
	}
	return nil
}
func (m *mockOutput) start() error { m.control.hit("start"); m.started = true; return nil }
func (m *mockOutput) probe(clock bool) (progressSample, error) {
	if clock {
		m.control.hit("padding")
	} else {
		m.control.hit("probe")
	}
	return progressSample{Submitted: m.submitted, Capacity: uint32(m.capacity), Padding: uint32(m.queued), PaddingValid: m.started}, m.paddingErr
}
func (m *mockOutput) write(pcm []float32, silent bool, rev uint64) (uint32, error) {
	m.control.hit("write")
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	m.submitted += uint64(len(pcm) / m.channels)
	if rev != m.control.revision.Load() || m.control.stopped.Load() {
		return 7, nil
	}
	m.control.hit("release")
	m.samples = append(m.samples, pcm...)
	m.silent = silent
	if silent {
		return 3, nil
	}
	m.writes.Add(1)
	return 9, nil
}
func (m *mockOutput) close() error { m.control.hit("close"); m.closed++; return nil }

func startMockRender(ctx context.Context, logf LogFunc, pull func([]float32) bool, open func(string) (*renderDevice, error)) (*RenderSink, error) {
	c := &mockControl{open: open}
	return startRender(ctx, RoutedRenderOptions{Initial: RouteIntent{Seq: 1}}, logf, pull, c.create)
}

func waitRoute(t *testing.T, s *RenderSink, match func(RouteSnapshot) bool) RouteSnapshot {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		r := s.RouteSnapshot()
		if match(r) {
			return r
		}
		select {
		case <-s.RouteChanged():
		case <-timeout.C:
			t.Fatalf("route timeout: %+v", s.RouteSnapshot())
		}
	}
}

func TestSetOutputDevice(t *testing.T) {
	var first, headset, replacement mockOutput
	var attempts []string
	permanent := errors.New("unsupported mix format")
	open := func(id string) (*renderDevice, error) {
		attempts = append(attempts, id)
		switch id {
		case "speakers", "monitor":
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
	c := &mockControl{open: open, lookup: func(id string) (string, error) {
		if id != "" {
			return id, nil
		}
		if first.closed == 0 {
			return "speakers", nil
		}
		return "monitor", nil
	}}
	s, err := startRender(t.Context(), RoutedRenderOptions{Initial: RouteIntent{Seq: 1}}, nil, func([]float32) bool { return false }, c.create)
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
	if !slices.Equal(attempts, []string{"speakers", "missing", "invalid-format", "headset", "monitor"}) || s.Stats().DeviceOpens != 3 {
		t.Fatal(attempts, s.Stats())
	}
	if first.closed != 1 || headset.closed != 1 || replacement.closed != 1 || s.Telemetry().ActiveDeviceID != "" {
		t.Fatal("unbalanced device lifetime")
	}
	if err := s.SetOutputDevice("headset"); !errors.Is(err, ErrRenderClosed) {
		t.Fatal(err)
	}
}

func TestPinnedWaitsForSameID(t *testing.T) {
	for _, failure := range []string{"padding", "write"} {
		t.Run(failure, func(t *testing.T) {
			var pinned, recovered mockOutput
			var gone, other atomic.Bool
			attempts := 0
			c := &mockControl{}
			c.lookup = func(id string) (string, error) {
				if id != "USB" {
					other.Store(true)
					return "speakers", nil
				}
				if gone.Load() {
					return "", &endpointError{stage: "get_state", hr: 0x80070490, cause: ErrOutputDeviceUnavailable}
				}
				return "USB", nil
			}
			c.open = func(id string) (*renderDevice, error) {
				attempts++
				if attempts == 1 {
					return pinned.device(id, 48000, 2, 3840), nil
				}
				return recovered.device(id, 44100, 1, 3528), nil
			}
			c.hook = func(point string) {
				if point == failure && attempts == 1 {
					gone.Store(true)
					if failure == "write" {
						pinned.writeErr = errChanged
					} else {
						pinned.paddingErr = errChanged
					}
				}
			}
			s, err := startRender(t.Context(), RoutedRenderOptions{Initial: RouteIntent{Seq: 1, DeviceID: "USB"}}, nil, func(dst []float32) bool { dst[0] = .5; return true }, c.create)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			r := waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RouteWaiting && r.Reason == ReasonTargetInactive })
			if r.RequestedID != "USB" || r.ActiveID != "" || r.Fallbacks != 0 {
				t.Fatal(r)
			}
			gone.Store(false)
			c.seq.Add(1)
			r = waitRoute(t, s, func(r RouteSnapshot) bool { return r.Generation == 2 })
			if r.ActiveID != "USB" || r.Switches != 0 || r.Recoveries != 1 || other.Load() {
				t.Fatal(r)
			}
			_ = s.Close()
			if pinned.closed != 1 || recovered.closed != 1 || attempts != 2 {
				t.Fatal("unbalanced reopen")
			}
		})
	}
}

func TestRouteDropsOldTail(t *testing.T) {
	for _, rate := range []int{24000, 48000} {
		var a, b mockOutput
		first := make(chan struct{})
		next := make(chan struct{})
		var notifyA, notifyB sync.Once
		c := &mockControl{open: func(id string) (*renderDevice, error) {
			if id == "default" {
				return a.device(id, 48000, 2, 480), nil
			}
			return b.device(id, rate, 1, 480), nil
		}}
		c.hook = func(point string) {
			if point != "release" {
				return
			}
			if a.closed == 0 {
				notifyA.Do(func() { close(first); a.writeErr = errAgain })
			} else {
				notifyB.Do(func() { close(next) })
			}
		}
		s, err := startRender(t.Context(), RoutedRenderOptions{Initial: RouteIntent{Seq: 1}}, nil, func(dst []float32) bool {
			for i := range dst {
				if a.closed == 0 {
					dst[i] = .75
				} else {
					dst[i] = -.25
				}
			}
			return true
		}, c.create)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		select {
		case <-first:
		case <-time.After(time.Second):
			t.Fatal("first write")
		}
		if err = s.SetOutputDevice("B"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-next:
		case <-time.After(time.Second):
			t.Fatal("new write")
		}
		_ = s.Close()
		if len(a.samples) != 960 || len(b.samples) == 0 || b.samples[0] >= 0 || b.samples[0] <= -.25 {
			t.Fatal("missing partial write or recovery fade")
		}
		for _, x := range b.samples {
			if x > 0 {
				t.Fatal("old tail crossed device generation")
			}
		}
	}
}

func TestBoundQueueAdjustsRenderRate(t *testing.T) {
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	var output mockOutput
	c := &mockControl{}
	s := &RenderSink{control: c, fence: 1}
	s.SetJitterBuffer(j)
	a := &PlaybackAuthorization{Revision: 1, MediaAllowed: true, SessionAllowed: true, PreferenceVerified: true, Volume: 100}
	c.publish(1, false)
	s.auth.Store(a)
	s.intent.Store(&RouteIntent{})
	output.control = c
	output.started = true
	i := 0
	p := renderSession{ctx: t.Context(), sink: s, device: output.device("default", 48000, 2, 3840), state: RouteSnapshot{Phase: RoutePlaying, ActiveID: "default"}, legacyPull: func(dst []float32) bool {
		_, action := j.Pop()
		i++
		return action == audio.PopDecode
	}}
	p.publish()
	p.resetPCM()
	for seq := range 108 {
		j.Push(audio.Packet{Seq: uint16(seq), Payload: []byte{0xf8, 0xff, 0xfe}})
		if seq >= 8 {
			if reason, err := p.pump(a, time.Now()); err != nil || reason != ReasonNone {
				t.Fatal(reason, err)
			}
		}
	}
	if got := s.Telemetry(); got.DriftPPM <= 0 || got.BufferedMs != 160 || got.OverflowDrops != 0 || got.ActiveDeviceID != "default" {
		t.Fatal(got)
	}
	if n := len(output.samples); n >= 100*audio.FrameFloats || n < 99*audio.FrameFloats || i != 100 || s.Stats().FramesPulled != 100 {
		t.Fatal(n, i)
	}
}

func TestDefaultMissingAndPermanentFailure(t *testing.T) {
	var explicit mockOutput
	stop := errors.New("permanent write failure")
	explicit.writeErr = stop
	open := func(id string) (*renderDevice, error) {
		if id == "default" {
			return nil, errChanged
		}
		return explicit.device(id, 48000, 2, 3840), nil
	}
	s, err := startMockRender(t.Context(), nil, func([]float32) bool { return false }, open)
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
	s, err := startMockRender(ctx, nil, func([]float32) bool { return false }, func(id string) (*renderDevice, error) {
		if id == "default" {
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
				if i == 12 {
					cancel()
				}
			}
		})
	}
	wg.Wait()
	if err := s.Close(); err != nil || s.Stats().DeviceOpens > uint64(opened.Load()) || uint64(opened.Load())-s.Stats().DeviceOpens > 1 {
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
		if id == "default" {
			return original.device("default", 48000, 2, 3840), nil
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
	s, err := startMockRender(t.Context(), nil, func([]float32) bool { return false }, open)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.SetOutputDevice("private")
	if !errors.Is(err, ErrOutputDeviceUnavailable) || OutputDiagnostic(err) != "stage=initialize HRESULT=0x8889000A" || s.Telemetry().ActiveDeviceID != "default" {
		t.Fatal(err)
	}
	if err = s.SetOutputDevice("private"); err != nil || s.Telemetry().ActiveDeviceID != "private" {
		t.Fatal(err)
	}
}

func TestDefaultFailureDiagnosticOnce(t *testing.T) {
	count := 0
	p := renderSession{sink: new(RenderSink), logf: func(format string, args ...any) {
		count++
		if format != "audio render: default unavailable (%v)" || OutputDiagnostic(args[0].(error)) != "stage=select_device HRESULT=0x80070490" {
			t.Fatal("lost default error")
		}
	}}
	for range 3 {
		if err := p.fail(&endpointError{"select_device", 0x80070490, errChanged}, ReasonTargetMissing); err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatal("repeated diagnostic", count)
	}
}
