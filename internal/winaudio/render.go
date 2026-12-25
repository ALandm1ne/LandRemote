package winaudio

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"landremote/internal/audio"
)

const pollInterval = 5 * time.Millisecond

var (
	ErrOutputDeviceUnavailable = errors.New("audio: output device unavailable")
	ErrRenderClosed            = errors.New("audio: render sink closed")
	errChanged                 = errors.New("audio device changed or invalidated")
	errAgain                   = errors.New("audio: render buffer full")
)

// Only WASAPI stage literals and numeric HRESULTs cross the log boundary.
// Never format arbitrary driver errors or endpoint identifiers here.
type endpointError struct {
	stage string
	hr    uint32
	cause error
}

func (e *endpointError) Error() string { return fmt.Sprintf("stage=%s HRESULT=0x%08X", e.stage, e.hr) }
func (e *endpointError) Unwrap() error { return e.cause }

func OutputDiagnostic(err error) string {
	var e *endpointError
	if errors.As(err, &e) {
		return e.Error()
	}
	switch {
	case errors.Is(err, ErrRenderClosed):
		return "stage=render_closed"
	case errors.Is(err, ErrOutputDeviceUnavailable):
		return "stage=unavailable"
	default:
		return "stage=select_device"
	}
}

type deviceRequest struct {
	id     string
	result chan error
}

type outputState struct {
	id                  string
	switches, fallbacks uint64
}

// SetOutputDevice waits for the render thread to open an active endpoint.
// An empty ID follows the console default. On failure the old route stays
// intact. Like Close, call outside PullFrame and Logf.
func (s *RenderSink) SetOutputDevice(deviceID string) error {
	if s.requests == nil {
		return ErrUnavailable
	}
	if strings.IndexByte(deviceID, 0) >= 0 || !utf8.ValidString(deviceID) {
		return ErrOutputDeviceUnavailable
	}
	req := deviceRequest{deviceID, make(chan error, 1)}
	select {
	case s.requests <- req:
		err := <-req.result // every accepted request gets exactly one reply
		if errors.Is(err, errChanged) {
			return errors.Join(ErrOutputDeviceUnavailable, err)
		}
		return err
	case <-s.done:
		return ErrRenderClosed
	}
}

// SetJitterBuffer associates the queue used by PullFrame for telemetry and
// smooth drift correction. Passing nil restores fixed-rate playback.
func (s *RenderSink) SetJitterBuffer(j *audio.JitterBuffer) { s.jitter.Store(j) }

// Telemetry combines the latest queue and output publications without blocking
// the audio thread. Switches count changes of physical ID after the first open.
// Fallbacks count lost explicit selections even when the default is not ready.
func (s *RenderSink) Telemetry() (t audio.TelemetrySnapshot) {
	if j := s.jitter.Load(); j != nil {
		t = j.Telemetry()
	}
	if out := s.output.Load(); out != nil {
		t.ActiveDeviceID, t.DeviceSwitches, t.DeviceFallbacks = out.id, out.switches, out.fallbacks
	}
	return t
}

// All backend operations, including opening a replacement, run on one OS thread.
type renderDriver interface {
	padding() (int, error)
	write(pcm []float32, silent bool) error
	close()
}

type renderDevice struct {
	renderDriver
	id                       string
	rate, channels, capacity int
}

// Stop discards submitted audio. On deliberate switches allow the normal
// 30 ms padding plus one frame to finish, even if the new mix format differs.
// A stalled or disconnected device must never hold the render thread forever.
func (d *renderDevice) drain() {
	deadline := time.Now().Add(3 * audio.FrameDuration)
	for time.Now().Before(deadline) {
		n, err := d.padding()
		if err != nil || n <= 0 {
			return
		}
		time.Sleep(min(pollInterval, time.Second*time.Duration(n)/time.Duration(d.rate)))
	}
}

type renderSession struct {
	sink              *RenderSink
	logf              LogFunc
	pullFrame         func([]float32) bool
	open              func(string) (*renderDevice, error)
	device            *renderDevice
	requested, lastID string
	defaultFailure    string
	output            outputState
	pcm               renderPCM
}

func startRender(ctx context.Context, logf LogFunc, pull func([]float32) bool, open func(string) (*renderDevice, error)) (*RenderSink, error) {
	if pull == nil {
		return nil, errors.New("audio render: missing frame callback")
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &RenderSink{cancel: cancel, done: make(chan struct{}), requests: make(chan deviceRequest)}
	ready := make(chan error, 1)
	go func() {
		defer close(s.done)
		defer cancel()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		p := renderSession{sink: s, logf: logf, pullFrame: pull, open: open}
		err := p.run(ctx, ready)
		if ctx.Err() == nil {
			s.err = err
		}
	}()
	if err := <-ready; err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (p *renderSession) publish() {
	state := p.output
	p.sink.output.Store(&state)
}

func (p *renderSession) selectDevice(id string) error {
	if p.device != nil && id == p.requested {
		if _, err := p.device.padding(); err == nil {
			return nil
		}
	}
	next, err := p.open(id)
	if err != nil {
		return err
	}
	if p.device != nil {
		p.device.drain()
		p.device.close()
	}
	p.defaultFailure = ""
	p.device, p.requested = next, id
	p.pcm.configure(next.rate, next.channels)
	if p.lastID != "" && p.lastID != next.id {
		p.output.switches++
	}
	p.lastID, p.output.id = next.id, next.id
	p.sink.opens.Add(1)
	p.publish()
	if p.logf != nil {
		p.logf("audio %s: opened (%d Hz, %d ch)", "render", next.rate, next.channels)
	}
	return nil
}

func (p *renderSession) disconnect() {
	if p.device != nil {
		p.device.close()
		p.device = nil
		p.output.id = ""
		p.publish()
	}
}

func (p *renderSession) openDefault() error {
	err := p.selectDevice("")
	if errors.Is(err, errChanged) {
		// Report each outage once, even if a missing default is retried for hours.
		if detail := OutputDiagnostic(err); p.logf != nil && detail != p.defaultFailure {
			p.defaultFailure = detail
			p.logf("audio render: default unavailable (%v)", err)
		}
		return nil // no default yet, keep accepting requests between retries
	}
	return err
}

func (p *renderSession) unavailable() {
	if p.logf != nil {
		p.logf("audio %s: default device unavailable or changed; reopening", "render")
	}
}

// A default change, removal notification, or invalidated padding/write all
// converge here. Retry the current default immediately, then back off only if
// the machine has no usable output.
func (p *renderSession) tick() error {
	if p.device == nil {
		return p.openDefault()
	}
	if err := p.pump(); !errors.Is(err, errChanged) {
		return err
	}
	if p.requested != "" {
		p.output.fallbacks++
		p.requested = ""
	}
	p.disconnect()
	p.unavailable()
	return p.openDefault()
}

func (p *renderSession) run(ctx context.Context, ready chan<- error) error {
	defer p.disconnect()
	err := ctx.Err()
	if err == nil {
		err = p.openDefault()
	}
	ready <- err
	if err != nil {
		return err
	}
	if p.device == nil {
		p.unavailable()
	}
	interval := func() time.Duration {
		if p.device == nil {
			return 500 * time.Millisecond
		}
		return pollInterval
	}
	ticker := time.NewTicker(interval())
	defer ticker.Stop()
	for ctx.Err() == nil {
		before := p.device
		select {
		case <-ctx.Done():
			return ctx.Err()
		case req := <-p.sink.requests:
			req.result <- p.selectDevice(req.id)
			if p.device == before {
				continue // a rejected selection must not postpone default retries
			}
			// Feed the new device immediately after draining the old one.
		case <-ticker.C:
		}
		if err := p.tick(); err != nil {
			return err
		}
		if (before == nil) != (p.device == nil) {
			ticker.Reset(interval())
		}
	}
	return ctx.Err()
}

// Keep the original stereo frame until all of it has been accepted. An
// invalidated write or a format switch can then retry just the unwritten tail.
type renderPCM struct {
	frame           [audio.FrameFloats]float32
	resampler       *audio.LinearResampler
	rate, channels  int
	converted       []float32
	offset, written int // source and destination frames respectively
	silent          bool
}

func (b *renderPCM) configure(rate, channels int) {
	if b.rate == rate && b.channels == channels {
		return
	}
	pending := b.written*b.channels < len(b.converted)
	if pending {
		// The actual converted length includes fractional drift correction.
		total := len(b.converted) / b.channels
		b.offset += (b.written*(audio.FrameSamples-b.offset) + total - 1) / total
	}
	b.rate, b.channels = rate, channels
	b.resampler = audio.NewLinearResampler(audio.SampleRate, audio.Channels, rate, channels)
	b.written, b.converted = 0, b.converted[:0]
	if pending {
		b.converted = b.resampler.Process(b.frame[b.offset*audio.Channels:], b.converted)
	}
}

func (p *renderSession) pump() error {
	d, b := p.device, &p.pcm
	padding, err := d.padding()
	if err != nil {
		return err
	}
	room := d.capacity - padding
	if room <= 0 {
		return nil
	}
	if b.written*d.channels == len(b.converted) {
		if padding > d.rate*3/100 {
			return nil
		}
		b.silent = p.sink.pull(b.frame[:], p.pullFrame)
		b.offset, b.written = 0, 0
		b.resampler.SetDriftPPM(p.sink.Telemetry().DriftPPM)
		b.converted = b.resampler.Process(b.frame[:], b.converted)
	}
	pending := b.converted[b.written*d.channels:]
	n := min(room, len(pending)/d.channels)
	if n == 0 {
		return nil
	}
	err = d.write(pending[:n*d.channels], b.silent || p.sink.Muted())
	if errors.Is(err, errAgain) {
		return nil
	}
	if err == nil {
		b.written += n
	}
	return err
}
