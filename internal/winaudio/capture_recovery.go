package winaudio

import (
	"context"
	"errors"
	"time"
)

const (
	captureWaitLimit      = 20 * time.Millisecond
	captureRecoveryWindow = 30 * time.Second
)

var (
	errActivationTimeout  = errors.New("audio capture: activation timed out")
	errCaptureRevoked     = errors.New("audio capture: authorization revoked")
	errCaptureBounds      = errors.New("audio capture: invalid buffer geometry")
	errCaptureWaitTimeout = errors.New("audio capture: event wait timeout")
)

type capturePacket struct {
	frames                   int
	flags                    uint32
	devicePosition, qpc100ns uint64
}

// The entire lifetime, including wait, read, and close, belongs to the
// caller's locked thread. A prepared source never produces packets.
type captureSource interface {
	format() captureFormat
	start() error
	read(dst []float32) (capturePacket, error)
	wait(context.Context, time.Duration) error
	close()
}

type captureOpener func(check func() error) (captureSource, error)

func captureBufferSize(f captureFormat) (int, error) {
	if f.rate < 8000 || f.rate > 384000 || f.channels < 1 || f.channels > 32 ||
		f.capacity < 1 || uint64(f.capacity) > 2*uint64(f.rate) {
		return 0, errCaptureBounds
	}
	n := uint64(f.capacity) * uint64(f.channels)
	if n*4 > 16<<20 {
		return 0, errCaptureBounds
	}
	return int(n), nil
}

// Reserve only the Start call. In particular, Leave runs before post-start
// validation, even when Start itself returned a device error.
func startCapture(h CaptureHooks, src captureSource) error {
	if h.AuthorizeStart != nil {
		if err := h.AuthorizeStart(); err != nil {
			return err
		}
	}
	var leave func()
	if h.EnterStart != nil {
		var ok bool
		leave, ok = h.EnterStart()
		if !ok || leave == nil {
			return errCaptureRevoked
		}
	}
	err := src.start()
	if leave != nil {
		leave()
	}
	if h.ValidateAfterStart != nil {
		if validation := h.ValidateAfterStart(); validation != nil {
			return validation
		}
	}
	if active := h.CheckActive(); active != nil {
		return active
	}
	return err
}

type captureRecovery struct {
	backend              CaptureBackend
	failures             int
	runningSince, outage time.Time
}

func (r *captureRecovery) started(now time.Time) {
	if r.outage.IsZero() {
		r.failures = 0
	}
	r.runningSince = now
}

// Only classified device errors and activation timeouts may reopen. The
// first successful Start ends the initial budget. Short-lived reopens keep
// the elevated backoff until the stream has run continuously for 30 s.
func (r *captureRecovery) retry(now time.Time, err error) (time.Duration, bool) {
	if !errors.Is(err, errChanged) && !errors.Is(err, errActivationTimeout) {
		return 0, false
	}
	if r.runningSince.IsZero() && r.outage.IsZero() {
		if r.failures >= 2 {
			return 0, false
		}
	} else {
		// A brief Start followed by another invalidation does not grant
		// an additional 30 s. Failed opens never count as healthy time.
		if !r.runningSince.IsZero() && now.Sub(r.runningSince) >= captureRecoveryWindow {
			r.failures = 0
			r.outage = time.Time{}
		}
		if r.outage.IsZero() {
			r.outage = now
		}
		r.runningSince = time.Time{}
	}
	delays := [...]time.Duration{250, 500, 1000, 2000, 5000}
	delay := delays[min(r.failures, len(delays)-1)] * time.Millisecond
	if r.backend == CaptureBackendEndpoint {
		delay = 500 * time.Millisecond
	}
	r.failures++
	if !r.outage.IsZero() && now.Add(delay).Sub(r.outage) >= captureRecoveryWindow {
		return 0, false
	}
	return delay, true
}

type captureSession struct {
	ctx      context.Context
	cfg      CaptureConfig
	stats    CaptureStats
	clock    *captureClock
	recovery captureRecovery
	qpc      func() uint64
}

func newCaptureSession(ctx context.Context, cfg CaptureConfig) (*captureSession, error) {
	h := &cfg.Hooks
	if h.OnSamples != nil && cfg.OnFrame != nil {
		return nil, errors.New("audio capture: both OnSamples and OnFrame supplied")
	}
	if h.OnSamples == nil {
		h.OnSamples = cfg.OnFrame
	}
	if h.OnSamples == nil {
		return nil, errors.New("audio capture: missing frame callback")
	}
	if cfg.Backend == CaptureBackendProcessLoopback && (h.AuthorizeStart == nil ||
		h.EnterStart == nil || h.ValidateAfterStart == nil || h.CheckActive == nil) {
		return nil, errCaptureRevoked
	}
	check := h.CheckActive
	h.CheckActive = func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if check != nil {
			return check()
		}
		return nil
	}
	s := &captureSession{ctx: ctx, cfg: cfg}
	s.recovery.backend = cfg.Backend
	s.clock = newCaptureClock(cfg, &s.stats)
	return s, nil
}

func (s *captureSession) checkpoint() error {
	if err := s.cfg.Hooks.CheckActive(); err != nil {
		return err
	}
	now := time.Now()
	if since := s.recovery.outage; !since.IsZero() && now.Sub(since) >= captureRecoveryWindow {
		return errors.New("audio capture: recovery budget exhausted")
	}
	if s.stats.DeviceOpens != 0 {
		return s.clock.idle(now)
	}
	return nil
}

func waitCapture(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func (s *captureSession) backoff(delay time.Duration) error {
	until := time.Now().Add(delay)
	for {
		if err := s.checkpoint(); err != nil {
			return err
		}
		now := time.Now()
		if !now.Before(until) {
			return nil
		}
		wait := min(captureWaitLimit, until.Sub(now))
		if s.stats.DeviceOpens != 0 {
			wait = s.clock.wait(now, wait)
		}
		if err := waitCapture(s.ctx, wait); err != nil {
			return err
		}
	}
}

// Select the opener once per epoch. No error, including access denied, can
// cause an implicit transition to a different capture backend.
func (s *captureSession) run(open captureOpener) error {
	for {
		if err := s.checkpoint(); err != nil {
			return err
		}
		err := s.attempt(open)
		if active := s.cfg.Hooks.CheckActive(); active != nil {
			return active
		}
		delay, retry := s.recovery.retry(time.Now(), err)
		if !retry {
			return err
		}
		if s.cfg.Logf != nil && s.recovery.failures == 1 {
			if s.cfg.Backend == CaptureBackendProcessLoopback {
				s.cfg.Logf("audio capture: process loopback unavailable; reopening")
			} else {
				s.cfg.Logf("audio %s: default device unavailable or changed; reopening", "capture")
			}
		}
		if err := s.backoff(delay); err != nil {
			return err
		}
	}
}

func (s *captureSession) attempt(open captureOpener) error {
	src, err := open(s.checkpoint)
	if err != nil {
		return err
	}
	defer src.close()
	f := src.format()
	n, err := captureBufferSize(f)
	if err != nil {
		return err
	}
	if err := s.checkpoint(); err != nil {
		return err
	}
	if err := startCapture(s.cfg.Hooks, src); err != nil {
		return err
	}
	now := time.Now()
	if err := s.clock.start(now, f.rate, f.layout); err != nil {
		return err
	}
	defer s.clock.close()
	if s.qpc != nil {
		s.clock.anchorQPC(now, s.qpc())
	}
	s.recovery.started(now)
	if s.stats.DeviceOpens > 0 {
		s.stats.Reopens++
	}
	s.stats.DeviceOpens++
	if s.cfg.Backend == CaptureBackendProcessLoopback {
		s.stats.ProcessOpens++
	} else {
		s.stats.EndpointOpens++
	}
	if s.cfg.Logf != nil {
		s.cfg.Logf("audio %s: opened (%d Hz, %d ch)", "capture", f.rate, f.channels)
	}
	raw := make([]float32, n)
	defer clear(raw)
	return s.drain(src, f, raw)
}

func (s *captureSession) drain(src captureSource, f captureFormat, raw []float32) error {
	check := s.cfg.Hooks.CheckActive
	for {
		// Drain before idle settlement, including on a wait timeout. An
		// empty wakeup must never rearm the packet deadline.
		if err := check(); err != nil {
			return err
		}
		for range 32 {
			if err := check(); err != nil {
				return err
			}
			pkt, err := src.read(raw)
			if errors.Is(err, errAgain) {
				if err := check(); err != nil {
					return err
				}
				if err := s.clock.idle(time.Now()); err != nil {
					return err
				}
				if err := check(); err != nil {
					return err
				}
				err = src.wait(s.ctx, s.clock.wait(time.Now(), captureWaitLimit))
				if errors.Is(err, errCaptureWaitTimeout) {
					s.stats.WaitTimeouts++
				} else if err != nil {
					return err
				}
				break
			}
			if err != nil {
				return err
			}
			if pkt.frames < 1 || pkt.frames > f.capacity || pkt.flags&^7 != 0 {
				return errCaptureBounds
			}
			if err := check(); err != nil {
				return err
			}
			if pkt.flags&captureDiscontinuity != 0 {
				s.stats.Discontinuities++
			}
			if pkt.flags&captureTimestampError != 0 {
				s.stats.TimestampErrors++
			}
			if err := s.clock.packet(time.Now(), raw[:pkt.frames*f.channels], pkt.flags, pkt.devicePosition, pkt.qpc100ns); err != nil {
				return err
			}
		}
	}
}
