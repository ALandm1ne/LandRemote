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
	layout                   audio.ChannelLayout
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
	prepared, applied                 *PlaybackAuthorization
	lastID, lastResolved, lastFailure string

	nextAudit, nextPoll, retryAt, healthySince time.Time
	recovering, stall, force                   bool
	failureLevel                               uint32
	budget                                     openBudget
	debounce                                   routeDebounce

	pcm                      renderPCM
	resume                   bool
	resumeUntil              time.Time
	nextUnavailable          time.Time
	lastReprime              time.Time
	watchdog                 progressWatchdog
	nextSample, lastPump     time.Time
	quietSince               time.Time
	noRoom, rejected, demand bool
	rejectedFrames           uint32
	hardwareQueued           uint32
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
		playout: playoutState{changes: make(chan playoutChange), serial: make(chan struct{}, 1)},
		opts:    opts, managed: managed, control: control, cancel: cancel, stopping: ctx.Done(), done: make(chan struct{}),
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
		old := s.playout.binding.Swap(nil)
		p.disconnect()
		if q := old.inventory(); q != nil {
			q.ResetPlayout()
		}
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
		case change := <-s.playout.changes:
			change.result <- p.applyPlayout(change)
			continue
		case req := <-s.requests:
			req.result <- p.selectDevice(req.id)
			continue
		case <-s.wake:
		case <-ticker.C:
		}
		now := time.Now()
		p.checkUnavailable(now)
		if a := s.auth.Load(); s.playout.required.Load() && s.playout.binding.Load() == nil && a.eligible() {
			// No authorized source yet. Still acknowledge mute/route fences,
			// but do not open or reprime hardware for a revoked receiver.
			if s.current(a) {
				p.apply(a)
			}
			continue
		}
		err = p.step(now)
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
	if q := p.pcm.binding.inventory(); q != nil {
		q.DiscardPrefetch()
	}
	p.resume = false
	p.pcm.cursor.Discard()
	p.pcm = renderPCM{fade: fade}
	if p.device != nil {
		p.pcm.err = p.pcm.cursor.Rebuild(p.device.config())
	}
}

func (d *renderDevice) config() audio.ResampleConfig {
	layout := d.layout
	if layout == audio.Unknown {
		layout, _ = audio.NormalizeLayout(d.channels, 0, false)
	}
	return audio.ResampleConfig{SrcRate: audio.SampleRate, SrcLayout: audio.StereoFLFR, DstRate: d.rate, DstLayout: layout}
}

func (p *renderSession) resetPCM() {
	if p.device != nil && p.resume && p.canResume() {
		// install increments the endpoint generation immediately after this
		// reset. A route or mute barrier invalidates the entire saved block.
		p.pcm.err = p.pcm.cursor.Rebuild(p.device.config())
		p.pcm.identity.Generation = p.state.Generation + 1
		p.pcm.identity.PulledAt = time.Now()
		p.resume = false
	} else {
		p.discardPCM(true)
	}
	p.resetProgress()
}

func (p *renderSession) resetProgress() {
	p.watchdog = progressWatchdog{}
	p.state.Suspect, p.state.ClockValid = false, false
	p.noRoom, p.rejected, p.demand = false, false, false
	p.nextSample, p.lastPump = time.Time{}, time.Time{}
	p.quietSince = time.Time{}
}

func (p *renderSession) canResume() bool {
	a := p.sink.auth.Load()
	b := &p.pcm
	return b.err == nil && b.cursor.Accepted != 0 && b.identity.matches(a, p.state.Generation) &&
		p.sink.validBinding(b.binding, a) && time.Now().Before(p.resumeUntil)
}

func (p *renderSession) disconnect() {
	if p.device != nil {
		p.sink.mu.Lock()
		p.sink.playout.status.QueuedFramesAtStop += uint64(p.hardwareQueued)
		p.sink.mu.Unlock()
		p.hardwareQueued = 0
		// The default-device debounce alone takes at least 160 ms. Bound
		// the interruption separately from a stale write on a live device.
		now := time.Now()
		p.resumeUntil = time.Time{}
		if now.Sub(p.pcm.identity.PulledAt) < reprimeGap {
			p.resumeUntil = now.Add(time.Second)
		}
		if q := p.pcm.binding.inventory(); q != nil && !now.Before(p.nextUnavailable) &&
			p.sink.validBinding(p.pcm.binding, p.sink.auth.Load()) {
			q.PlayoutUnavailable()
			p.nextUnavailable = now.Add(audio.FrameDuration)
		}
		if d, ok := p.device.renderDriver.(interface{ stopReset() error }); ok {
			// Always close on this owner, including after a failed Reset.
			if err := d.stopReset(); err != nil && p.logf != nil {
				p.logf("audio render: retrying (%v)", err)
			}
		}
		if err := p.device.close(); err != nil && p.sink.closing.Load() && p.sink.err == nil {
			p.sink.err = err
		}
		p.device = nil
	}
	p.state.ActiveID = ""
	p.resume = p.canResume()
	if !p.resume {
		p.discardPCM(true)
	}
	p.resetProgress()
}

func (p *renderSession) reprime(a *PlaybackAuthorization) bool {
	if p.resume && p.canResume() {
		return true
	}
	if p.sink.managed && !p.sink.opts.Reprime(a.MediaEpoch, a.Barrier) {
		return false
	}
	p.lastReprime = time.Now()
	return true
}

// Preparing a media barrier is independent of device selection. The output
// worker can still be delivering the matching intent when a receiver binds.
func (p *renderSession) prepareMedia(a *PlaybackAuthorization) bool {
	if p.prepared == a {
		return true
	}
	prev := p.prepared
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
	p.prepared = a
	return true
}

func (p *renderSession) apply(a *PlaybackAuthorization) bool {
	if p.applied == a {
		return true
	}
	if !p.prepareMedia(a) || !p.sink.current(a) {
		return false
	}
	p.applied = a
	p.state.AppliedRevision, p.state.Revision = a.Revision, a.Revision
	p.publish()
	return true
}

const reprimeGap = 150 * time.Millisecond

type renderPCM struct {
	frame        [audio.FrameFloats]float32
	cursor       renderCursor
	identity     FrameIdentity
	binding      *PlayoutBinding
	silent, fade bool
	err          error
}

func (b *renderPCM) generation() uint64 {
	if b.binding != nil {
		return b.binding.Generation
	}
	return 0
}

func (p *renderSession) produce(a *PlaybackAuthorization) bool {
	b := &p.pcm
	ppm := 0
	if b.binding != nil {
		ppm = b.binding.Queue.Telemetry().DriftPPM
	}
	n, err := b.cursor.produce(ppm, a.MediaEpoch, b.generation(), a.Barrier)
	if err != nil {
		b.err = err
		return false
	}
	if q := b.binding.inventory(); q != nil && n > 0 {
		q.AdvancePlayout(n)
	}
	pcm := b.cursor.Pending.PCM
	if len(pcm) == 0 {
		return false
	}
	// Even a silent source packet may leave a real FIR tail.
	b.silent = audio.IsExactSilence(pcm)
	p.demand = !b.silent
	var clipped uint64
	for i, x := range pcm {
		if x > 1 || x < -1 {
			pcm[i] = min(float32(1), max(float32(-1), x))
			clipped++
		}
	}
	if clipped != 0 {
		p.sink.mu.Lock()
		p.sink.playout.status.ClippedSamples += clipped
		p.sink.mu.Unlock()
	}
	return true
}

func (p *renderSession) fill(a *PlaybackAuthorization) bool {
	s, b := p.sink, &p.pcm
	binding := s.playout.binding.Load()
	if !s.current(a) || !s.validBinding(binding, a) || b.err != nil {
		return false
	}
	b.binding = binding
	if b.cursor.Accepted != 0 && p.produce(a) {
		return true
	}
	if b.err != nil {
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
		b.silent = !frame.HavePCM || frame.Kind == FrameSilence || !a.audible() || audio.IsExactSilence(b.frame[:])
		if b.silent {
			s.silent.Add(1)
			clear(b.frame[:])
			b.identity = FrameIdentity{a.Revision, a.Barrier, a.MediaEpoch, a.RouteSeq, generation, at}
		} else if !b.identity.matches(a, generation) {
			return false
		}
	} else {
		b.silent = s.pull(b.frame[:], p.legacyPull)
		b.identity = FrameIdentity{a.Revision, a.Barrier, a.MediaEpoch, a.RouteSeq, generation, at}
	}
	if !s.current(a) || !s.validBinding(binding, a) || time.Since(at) > reprimeGap {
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
	b.err = b.cursor.accept(b.frame[:])
	return b.err == nil && p.produce(a)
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
	if !s.validBinding(s.playout.binding.Load(), a) {
		return ReasonNone, nil
	}
	if b.err != nil {
		return ReasonUnsupportedFormat, b.err
	}
	pending := b.cursor.Pending.remaining()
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
	p.hardwareQueued = probe.Padding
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
		pending = b.cursor.Pending.remaining()
	}
	n := min(room, pending)
	if n <= 0 || !s.current(a) || p.ctx.Err() != nil {
		return ReasonNone, nil
	}
	chunk := &b.cursor.Pending
	if !b.identity.matches(a, p.state.Generation) || chunk.Epoch != a.MediaEpoch ||
		chunk.Generation != b.generation() || chunk.MuteGeneration != a.Barrier ||
		(!b.silent && (!a.audible() || p.state.Phase != RoutePlaying ||
			p.state.ActiveID == "" || (a.RequestedID != "" && a.RequestedID != p.state.ActiveID))) {
		p.resetPCM()
		return ReasonNone, nil
	}
	part := chunk.PCM[chunk.Written*d.channels : (chunk.Written+n)*d.channels]
	if !s.beginWrite(a, b.binding) {
		return ReasonNone, nil
	}
	flags, err := d.write(part, b.silent, a.Revision)
	if flags&1 != 0 {
		p.hardwareQueued += uint32(n)
	}
	s.finishWrite(a, b.binding, p.state.Generation, n, flags, err)
	switch {
	case errors.Is(err, errAgain):
		p.noRoom, p.rejected = true, false
	case errors.Is(err, errWriteRejected):
		p.noRoom = false
		p.rejected, p.rejectedFrames = true, uint32(n)
	case err != nil:
		return ReasonNone, err
	case flags&4 != 0 || !s.current(a) || !s.validBinding(b.binding, a):
		p.resetPCM()
	case flags&1 != 0:
		if err := b.cursor.Commit(n, a.MediaEpoch, b.generation(), a.Barrier); err != nil {
			return ReasonNone, err
		}
		p.rejected, p.noRoom = false, false
	default:
		return ReasonNone, errWriteRejected
	}
	return ReasonNone, nil
}
