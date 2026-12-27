package winaudio

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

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

// SetOutputDevice is a transaction. A rejected synchronous selection leaves
// the old client, intent and authorization intact.
func (s *RenderSink) SetOutputDevice(id string) error {
	if s.managed {
		return ErrRouteManaged
	}
	if s.requests == nil {
		return ErrUnavailable
	}
	if !validID(id) {
		return ErrOutputDeviceUnavailable
	}
	req := deviceRequest{id, make(chan error, 1)}
	select {
	case <-s.stopping:
		return ErrRenderClosed
	case s.requests <- req:
		select {
		case err := <-req.result:
			if errors.Is(err, errChanged) {
				return errors.Join(ErrOutputDeviceUnavailable, err)
			}
			return err
		case <-s.stopping:
			return ErrRenderClosed
		}
	}
}

func (s *RenderSink) SetJitterBuffer(j *audio.JitterBuffer) { s.jitter.Store(j) }

func (s *RenderSink) Telemetry() (t audio.TelemetrySnapshot) {
	if j := s.jitter.Load(); j != nil {
		t = j.Telemetry()
	}
	r := s.RouteSnapshot()
	t.ActiveDeviceID, t.DeviceSwitches, t.DeviceFallbacks = r.ActiveID, r.Switches, r.Fallbacks
	return t
}

var (
	errStartup       = errors.New("audio: candidate did not consume silence")
	errBudget        = errors.New("audio: reopen budget exhausted")
	errWriteRejected = errors.New("audio: render write rejected")
)

// Only publish and heartbeat may execute off the owning OS thread.
type renderControl interface {
	publish(uint64, bool)
	heartbeat() (uint64, uint32)
	openWatch() (renderWatch, error)
	destroy()
}
type renderWatch interface {
	poll() (uint64, uint32, error)
	resolve(string) (string, error)
	prepare(string) (*renderDevice, error)
	close() error
}
type renderDriver interface {
	prime(int) error
	start() error
	probe(bool) (progressSample, error)
	write([]float32, bool, uint64) (uint32, error)
	close() error
}
type renderDevice struct {
	renderDriver
	id                       string
	rate, channels, capacity int
}

type renderSession struct {
	ctx        context.Context
	sink       *RenderSink
	logf       LogFunc
	legacyPull func([]float32) bool

	watch                             renderWatch
	device                            *renderDevice
	intent                            RouteIntent
	state                             RouteSnapshot
	applied                           *PlaybackAuthorization
	lastID, lastResolved, lastFailure string

	nextAudit, nextPoll, retryAt, healthySince time.Time
	recovering, stall, force                   bool
	failureLevel                               uint32
	budget                                     openBudget
	debounce                                   routeDebounce

	pcm                      renderPCM
	lastReprime              time.Time
	watchdog                 progressWatchdog
	nextSample, lastPump     time.Time
	quietSince               time.Time
	noRoom, rejected, demand bool
	rejectedFrames           uint32
}

func startRender(parent context.Context, opts RoutedRenderOptions, logf LogFunc, pull func([]float32) bool, create func() (renderControl, error)) (*RenderSink, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if !validID(opts.Initial.DeviceID) {
		return nil, ErrOutputDeviceUnavailable
	}
	managed := pull == nil
	var a *PlaybackAuthorization
	if managed {
		if opts.Authorization == nil || opts.PullFrame == nil || opts.Reprime == nil {
			return nil, errors.New("audio: incomplete render callbacks")
		}
		a = opts.Authorization()
		if !a.matches(opts.Initial) || a.Revision == 0 || a.Closing {
			return nil, ErrStaleAuthorization
		}
	} else {
		a = &PlaybackAuthorization{Revision: 1, Barrier: 1, MediaEpoch: 1, RouteSeq: opts.Initial.Seq, RequestedID: opts.Initial.DeviceID, MediaAllowed: true, SessionAllowed: true, PreferenceVerified: true, Volume: 100}
	}
	control, err := create()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	s := &RenderSink{
		opts: opts, managed: managed, control: control, cancel: cancel, stopping: ctx.Done(), done: make(chan struct{}),
		requests: make(chan deviceRequest), wake: make(chan struct{}, 1), changed: make(chan struct{}, 1),
		stopMonitor: make(chan struct{}), monitorDone: make(chan struct{}), fence: a.Revision,
	}
	control.publish(a.Revision, false)
	s.auth.Store(a)
	s.intent.Store(&opts.Initial)
	r := RouteSnapshot{Seq: opts.Initial.Seq, RequestedID: opts.Initial.DeviceID, Revision: a.Revision}
	s.route.Store(&r)
	p := &renderSession{ctx: ctx, sink: s, logf: logf, legacyPull: pull, state: r, intent: opts.Initial, force: opts.Initial.Force}
	ready := make(chan error, 1)
	go s.monitor(ctx)
	go p.run(ready)
	if err = <-ready; err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (p *renderSession) run(ready chan<- error) {
	s := p.sink
	runtime.LockOSThread()
	defer func() {
		s.stop()
		p.disconnect()
		if p.watch != nil {
			if err := p.watch.close(); err != nil && s.err == nil {
				s.err = err
			}
		}
		runtime.UnlockOSThread()
		close(s.stopMonitor)
		<-s.monitorDone
		s.mu.Lock()
		s.control.destroy()
		s.control = nil
		s.mu.Unlock()
		// Cancellation can win the race against the closing notification.
		// Acknowledge that final barrier only after native teardown and after
		// the media owner has discarded its matching decoder history.
		if a := s.auth.Load(); a.Closing && a != p.applied && p.reprime(a) {
			p.state.Revision, p.state.AppliedRevision = a.Revision, a.Revision
		}
		p.state.Phase, p.state.Reason = RouteClosed, ReasonCanceled
		p.publish()
		isolatedOwner.CompareAndSwap(s, nil)
		close(s.done)
	}()
	if s.managed {
		ready <- nil
	}
	err := p.step(time.Now())
	if !s.managed {
		ready <- err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for err == nil && p.ctx.Err() == nil {
		select {
		case <-p.ctx.Done():
			return
		case req := <-s.requests:
			req.result <- p.selectDevice(req.id)
			continue
		case <-s.wake:
		case <-ticker.C:
		}
		err = p.step(time.Now())
	}
	if err != nil && p.ctx.Err() == nil {
		s.err = err
	}
}

func (p *renderSession) publish() {
	r := p.state
	old := p.sink.route.Load()
	if old != nil && *old == r {
		return
	}
	var elapsed time.Duration
	if old != nil && old.AppliedRevision != r.AppliedRevision {
		p.sink.mu.Lock()
		if p.sink.fence == r.AppliedRevision && !p.sink.requestedAt.IsZero() {
			elapsed = time.Since(p.sink.requestedAt)
		}
		p.sink.mu.Unlock()
	}
	p.sink.route.Store(&r)
	signal(p.sink.changed)
	p.sink.event(0, elapsed)
}

func (p *renderSession) discardPCM(fade bool) {
	p.pcm = renderPCM{fade: fade}
	if d := p.device; d != nil {
		p.pcm.resampler = audio.NewLinearResampler(audio.SampleRate, audio.Channels, d.rate, d.channels)
	}
}

func (p *renderSession) resetPCM() {
	p.discardPCM(true)
	p.watchdog = progressWatchdog{}
	p.state.Suspect, p.state.ClockValid = false, false
	p.noRoom, p.rejected, p.demand = false, false, false
	p.nextSample, p.lastPump = time.Time{}, time.Time{}
	p.quietSince = time.Time{}
}

func (p *renderSession) disconnect() {
	if p.device != nil {
		if err := p.device.close(); err != nil && p.sink.closing.Load() && p.sink.err == nil {
			p.sink.err = err
		}
		p.device = nil
	}
	p.state.ActiveID = ""
	p.resetPCM()
}

func (p *renderSession) reprime(a *PlaybackAuthorization) bool {
	if p.sink.managed && !p.sink.opts.Reprime(a.MediaEpoch, a.Barrier) {
		return false
	}
	p.lastReprime = time.Now()
	return true
}

func (p *renderSession) apply(a *PlaybackAuthorization) bool {
	if p.applied == a {
		return true
	}
	prev := p.applied
	if prev != nil && (prev.Barrier != a.Barrier || prev.MediaEpoch != a.MediaEpoch) {
		if p.device != nil && prev.MediaEpoch != a.MediaEpoch {
			// Even if revocation and regrant were coalesced, discard the
			// previous media epoch's queued WASAPI buffers.
			p.disconnect()
			p.state.Phase = RouteResolving
		} else {
			p.resetPCM()
		}
		if !p.reprime(a) {
			return false
		}
	} else {
		p.discardPCM(p.pcm.fade)
	}
	if !p.sink.current(a) {
		return false
	}
	p.applied = a
	p.state.AppliedRevision, p.state.Revision = a.Revision, a.Revision
	p.publish()
	return true
}

const reprimeGap = 150 * time.Millisecond

// No source, converted tail or interpolation history survives resetPCM.
type renderPCM struct {
	frame        [audio.FrameFloats]float32
	resampler    audio.Resampler
	converted    []float32
	written      int
	identity     FrameIdentity
	silent, fade bool
}

func (p *renderSession) fill(a *PlaybackAuthorization) bool {
	s, b := p.sink, &p.pcm
	if !s.current(a) {
		return false
	}
	generation := p.state.Generation
	clear(b.frame[:])
	at := time.Now()
	if s.managed {
		frame := s.opts.PullFrame(b.frame[:], a)
		s.pulls.Add(1)
		b.identity = frame.Identity
		b.identity.Generation, b.identity.PulledAt = generation, at
		b.silent = !frame.HavePCM || frame.Kind == FrameSilence || !a.audible() || audio.IsSilent(b.frame[:])
		if b.silent {
			s.silent.Add(1)
			clear(b.frame[:])
		} else if !b.identity.matches(a, generation) {
			return false
		}
	} else {
		b.silent = s.pull(b.frame[:], p.legacyPull)
		b.identity = FrameIdentity{a.Revision, a.Barrier, a.MediaEpoch, a.RouteSeq, generation, at}
	}
	if !s.current(a) || time.Since(at) > reprimeGap {
		return false
	}
	if b.fade && !b.silent {
		const fadeFrames = audio.SampleRate / 200
		for i := range fadeFrames {
			gain := float32(i+1) / float32(fadeFrames)
			for ch := range audio.Channels {
				b.frame[i*audio.Channels+ch] *= gain
			}
		}
		b.fade = false
	}
	b.resampler.SetDriftPPM(s.Telemetry().DriftPPM)
	b.converted = b.resampler.Process(b.frame[:], b.converted)
	b.written = 0
	p.demand = !b.silent
	return true
}

func (p *renderSession) pump(a *PlaybackAuthorization, now time.Time) (RouteReason, error) {
	s, d, b := p.sink, p.device, &p.pcm
	if !p.lastPump.IsZero() && now.Sub(p.lastPump) > reprimeGap {
		p.resetPCM()
		if !p.reprime(a) {
			return ReasonNone, nil
		}
		p.nextAudit = time.Time{}
		return ReasonNone, nil
	}
	p.lastPump = now
	check := !now.Before(p.nextSample)
	probe, err := d.probe(check)
	if err != nil {
		return ReasonNone, err
	}
	if !s.current(a) || time.Since(now) > reprimeGap {
		return ReasonNone, nil
	}
	if probe.Capacity != uint32(d.capacity) {
		probe.PaddingValid = false
	}
	pending := len(b.converted)/d.channels - b.written
	if check {
		probe.At, probe.Generation, probe.Rate = now, p.state.Generation, uint32(d.rate)
		probe.PendingFrames = uint32(pending)
		if p.rejected {
			probe.PendingFrames = p.rejectedFrames
		}
		probe.WantPlayback = a.audible() && p.demand
		probe.WriteNoRoom, probe.WriteRejected = p.noRoom, p.rejected
		p.noRoom, p.rejected = false, false
		wasSuspect := p.state.Suspect
		reason := p.watchdog.observe(probe)
		p.nextSample = now.Add(p.watchdog.interval())
		p.state.Suspect, p.state.ClockValid = p.watchdog.suspect(), p.watchdog.clockTrusted()
		if reason != ReasonNone {
			return reason, nil
		}
		if p.state.Suspect && !wasSuspect {
			p.nextAudit = time.Time{}
		}
	}
	if !probe.PaddingValid || probe.Padding > probe.Capacity || uint64(probe.Padding) > probe.Submitted || p.watchdog.invalidPadding() {
		return ReasonNone, nil
	}
	room := d.capacity - int(probe.Padding)
	// A driver can freeze while its last buffer contains silence. Without a
	// bounded pull, a full queue would hide resumed demand indefinitely.
	if a.audible() && !p.demand && (room == 0 || int(probe.Padding) > d.rate*3/100) {
		if p.quietSince.IsZero() {
			p.quietSince = now
		} else if now.Sub(p.quietSince) >= reprimeGap {
			p.quietSince = now
			p.discardPCM(true)
			if !p.fill(a) {
				p.discardPCM(true)
			}
			return ReasonNone, nil
		}
	} else {
		p.quietSince = time.Time{}
	}
	if room <= 0 {
		p.noRoom = true
		return ReasonNone, nil
	}
	// Dropping a stale tail must not erase evidence of a blocked device.
	if pending > 0 && time.Since(b.identity.PulledAt) > reprimeGap {
		p.discardPCM(true)
		pending = 0
	}
	if pending == 0 {
		if int(probe.Padding) > d.rate*3/100 {
			return ReasonNone, nil
		}
		if !p.fill(a) {
			p.resetPCM()
			return ReasonNone, nil
		}
		pending = len(b.converted) / d.channels
	}
	n := min(room, pending)
	if n <= 0 || !s.current(a) || p.ctx.Err() != nil {
		return ReasonNone, nil
	}
	if !b.silent && (!a.audible() || !b.identity.matches(a, p.state.Generation) ||
		p.state.Phase != RoutePlaying || p.state.ActiveID == "" || (a.RequestedID != "" && a.RequestedID != p.state.ActiveID)) {
		p.resetPCM()
		return ReasonNone, nil
	}
	part := b.converted[b.written*d.channels : (b.written+n)*d.channels]
	flags, err := d.write(part, b.silent, a.Revision)
	switch {
	case errors.Is(err, errAgain):
		p.noRoom, p.rejected = true, false
	case errors.Is(err, errWriteRejected):
		p.noRoom = false
		p.rejected, p.rejectedFrames = true, uint32(n)
	case err != nil:
		return ReasonNone, err
	case flags&4 != 0 || !s.current(a):
		p.resetPCM()
	case flags&1 != 0:
		b.written += n
		p.rejected, p.noRoom = false, false
	default:
		return ReasonNone, errWriteRejected
	}
	return ReasonNone, nil
}
