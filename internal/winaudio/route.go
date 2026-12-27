package winaudio

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type RouteIntent struct {
	Seq      uint64
	DeviceID string
	Force    bool
}

type RoutePhase uint8

const (
	RouteIdle RoutePhase = iota
	RouteResolving
	RouteOpening
	RoutePriming
	RoutePlaying
	RouteWaiting
	RouteFailed
	RouteClosed
)

type RouteReason uint8

const (
	ReasonNone RouteReason = iota
	ReasonUserSelection
	ReasonDefaultChanged
	ReasonTargetMissing
	ReasonTargetInactive
	ReasonDeviceInvalidated
	ReasonDeviceInUse
	ReasonServiceUnavailable
	ReasonResourcesInvalidated
	ReasonUnsupportedFormat
	ReasonInvalidPadding
	ReasonNoProgress
	ReasonWriteBlocked
	ReasonStartupTimeout
	ReasonBackendFailure
	ReasonBackendUnresponsive
	ReasonSessionUnavailable
	ReasonMediaUnavailable
	ReasonCircuitOpen
	ReasonCanceled
)

type RouteSnapshot struct {
	Seq, Revision, AppliedRevision                      uint64
	AttemptID, Generation, WatchGeneration, TopologySeq uint64
	Phase                                               RoutePhase
	Reason                                              RouteReason
	RequestedID, ActiveID                               string
	Debouncing, Suspect, ClockValid                     bool
	RetryCount, RetryAfterMS                            uint32
	Opens, Switches, Fallbacks, Recoveries, Stalls      uint64
}

type RoutedRenderOptions struct {
	Initial       RouteIntent
	Authorization func() *PlaybackAuthorization
	PullFrame     func(dst []float32, expected *PlaybackAuthorization) PulledFrame
	Reprime       func(expectedEpoch, expectedBarrier uint64) bool
	OnEvent       func(RenderEvent)
	SetMuted      func(bool)
}

var (
	ErrRouteManaged        = errors.New("audio: route is managed by playback controller")
	ErrStaleRoute          = errors.New("audio: superseded route")
	ErrBackendUnresponsive = errors.New("audio: previous render owner still busy")
	isolatedOwner          atomic.Pointer[RenderSink]
)

func validID(id string) bool {
	return len(id) <= 512 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func OpenRoutedRenderSink(ctx context.Context, opts RoutedRenderOptions) (*RenderSink, error) {
	if !Available {
		return nil, ErrUnavailable
	}
	if isolatedOwner.Load() != nil {
		return nil, ErrBackendUnresponsive
	}
	return startRender(ctx, opts, nil, nil, newRenderControl)
}

func openLegacyRender(ctx context.Context, logf LogFunc, pull func([]float32) bool) (*RenderSink, error) {
	if pull == nil {
		return nil, errors.New("audio render: missing frame callback")
	}
	return startRender(ctx, RoutedRenderOptions{Initial: RouteIntent{Seq: 1}}, logf, pull, newRenderControl)
}

func (s *RenderSink) RequestRoute(intent RouteIntent) error {
	if !s.managed {
		return ErrUnavailable
	}
	if !validID(intent.DeviceID) {
		return ErrOutputDeviceUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() || s.auth.Load().Closing {
		return ErrRenderClosed
	}
	if intent.Seq <= s.intent.Load().Seq {
		return ErrStaleRoute
	}
	// A bare intent may arrive before the matching authorization. Block the
	// previous client until the new revision has also been installed.
	if a := s.auth.Load(); !a.matches(intent) && s.fence == a.Revision {
		s.control.publish(0, false)
	}
	s.intent.Store(&intent)
	signal(s.wake)
	return nil
}

func (s *RenderSink) RouteSnapshot() RouteSnapshot {
	var r RouteSnapshot
	if snap := s.route.Load(); snap != nil {
		r = *snap
	}
	if a := s.auth.Load(); a != nil {
		r.Revision = a.Revision
	}
	s.mu.Lock()
	if s.blocked && r.Phase != RouteClosed {
		r.Phase, r.Reason = RouteFailed, ReasonBackendUnresponsive
	}
	s.mu.Unlock()
	return r
}

func (s *RenderSink) RouteChanged() <-chan struct{} { return s.changed }
func (s *RenderSink) Done() <-chan struct{} {
	if s.done == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.done
}

func (s *RenderSink) closeLocked() {
	if !s.closing.Swap(true) {
		s.control.publish(s.fence, true)
		s.cancel()
	}
}

func (s *RenderSink) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

func (s *RenderSink) CloseContext(ctx context.Context) error {
	if s.cancel == nil {
		return ErrUnavailable
	}
	s.stop()
	select {
	case <-s.done:
		return s.err
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-s.done:
			return s.err
		default:
			if s.control != nil {
				s.isolateLocked()
			}
		}
		return ctx.Err()
	}
}

// Each prepare has at most three native Activate calls. Reserving all three
// before entering COM also bounds malformed formats and partial opens.
type openAttempt struct {
	at                  time.Time
	target              string
	retry, stall, force bool
}
type openBudget struct{ recent []openAttempt }

func (b *openBudget) reserve(a openAttempt) bool {
	for len(b.recent) > 0 && a.at.Sub(b.recent[0].at) >= time.Minute {
		b.recent = b.recent[1:]
	}
	if len(b.recent) >= 60 {
		return false
	}
	failures, stalls := 0, 0
	for _, prev := range b.recent {
		age := a.at.Sub(prev.at)
		if prev.stall && age < 10*time.Second {
			stalls++
		}
		if prev.target != a.target {
			continue
		}
		if prev.retry {
			failures++
		}
		if prev.force && a.force && age < time.Second {
			return false
		}
	}
	if (a.retry && failures >= 8) || (a.stall && stalls >= 3) {
		return false
	}
	b.recent = append(b.recent, a)
	return true
}

func backoff(reason RouteReason, level uint32) time.Duration {
	sequence := []int{500, 1000, 2000, 5000}
	switch reason {
	case ReasonTargetMissing, ReasonTargetInactive:
		sequence = []int{100, 200, 400, 800, 1000}
	case ReasonDeviceInvalidated, ReasonResourcesInvalidated:
		sequence = []int{50, 100, 200, 400, 800, 1500}
	case ReasonDeviceInUse, ReasonStartupTimeout:
		sequence = []int{250, 500, 1000, 2000, 5000}
	case ReasonUnsupportedFormat:
		return 30 * time.Second
	case ReasonNoProgress, ReasonInvalidPadding, ReasonWriteBlocked:
		sequence = []int{0, 500, 1000, 2000, 5000}
	case ReasonCircuitOpen:
		sequence = []int{15000, 30000}
	}
	return time.Duration(sequence[min(int(level), len(sequence)-1)]) * time.Millisecond
}

func failureReason(err error) RouteReason {
	// A successful lookup can still yield an inactive endpoint. The native
	// layer uses E_NOTFOUND for both cases and preserves the distinction here.
	if errors.Is(err, ErrOutputDeviceUnavailable) {
		return ReasonTargetInactive
	}
	var e *endpointError
	if errors.As(err, &e) {
		switch e.hr {
		case 0x80070490:
			return ReasonTargetMissing
		case 0x8889000a:
			return ReasonDeviceInUse
		case 0x88890010, 0x800706ba:
			return ReasonServiceUnavailable
		case 0x88890026:
			return ReasonResourcesInvalidated
		case 0x88890008:
			return ReasonUnsupportedFormat
		case 0x800704d5:
			return ReasonCircuitOpen
		}
	}
	switch {
	case errors.Is(err, errChanged):
		return ReasonDeviceInvalidated
	case errors.Is(err, errStartup):
		return ReasonStartupTimeout
	case errors.Is(err, errBudget):
		return ReasonCircuitOpen
	default:
		return ReasonBackendFailure
	}
}

// A single owner performs all lookups. Topology notifications only schedule a
// fresh eConsole/ACTIVE lookup and never select the device themselves.
type routeDebounce struct {
	target     string
	first, due time.Time
	verifying  bool
}

func (d *routeDebounce) stable(id string, now time.Time) bool {
	if d.first.IsZero() {
		d.first = now
	}
	if d.target != id {
		d.target = id
		d.verifying = false
		d.due = now.Add(120 * time.Millisecond)
		if limit := d.first.Add(450 * time.Millisecond); d.due.After(limit) {
			d.due = limit
		}
	}
	if now.Before(d.due) {
		return false
	}
	if !d.verifying {
		d.verifying = true
		d.due = now.Add(40 * time.Millisecond)
		return false
	}
	*d = routeDebounce{}
	return true
}

// step is owned by the locked render thread. Waiting never releases the
// observer and never substitutes an empty device ID for a failed pin.
func (p *renderSession) step(now time.Time) error {
	s := p.sink
	defer p.publish()
	i := *s.intent.Load()
	a := s.auth.Load()
	if i.Seq != p.intent.Seq {
		rebuild := i.Force || i.DeviceID != p.intent.DeviceID
		p.intent = i
		p.state.Seq, p.state.RequestedID = i.Seq, i.DeviceID
		if rebuild {
			p.disconnect()
			p.force = i.Force
			p.state.Phase, p.state.Reason = RouteResolving, ReasonUserSelection
			p.retryAt, p.nextAudit = time.Time{}, time.Time{}
			p.state.RetryAfterMS, p.state.RetryCount, p.failureLevel = 0, 0, 0
			p.debounce = routeDebounce{}
			p.state.Debouncing, p.recovering, p.stall = false, false, false
		}
	}
	if !a.matches(i) || !s.current(a) {
		return nil
	}
	if !a.eligible() {
		if p.device != nil {
			p.disconnect()
		}
		p.state.Phase, p.state.Reason = RouteIdle, ReasonMediaUnavailable
		if !a.SessionAllowed {
			p.state.Reason = ReasonSessionUnavailable
		}
		p.apply(a)
		return nil
	}
	if !p.apply(a) {
		return nil
	}
	if p.watch == nil {
		if now.Before(p.retryAt) {
			return nil
		}
		w, err := s.control.openWatch()
		if err != nil {
			return p.fail(err, failureReason(err))
		}
		p.watch = w
		p.state.WatchGeneration++
		p.state.TopologySeq = 0
	}
	waiting := p.device == nil && now.Before(p.retryAt)
	if waiting && now.Before(p.nextPoll) && now.Before(p.nextAudit) {
		return nil
	}
	seq, dirty, err := p.watch.poll()
	if err != nil {
		_ = p.watch.close()
		p.watch = nil
		return p.fail(err, failureReason(err))
	}
	notified := seq != p.state.TopologySeq || dirty != 0
	p.state.TopologySeq = seq
	if waiting {
		p.nextPoll = now.Add(50 * time.Millisecond)
		if !notified && now.Before(p.nextAudit) {
			return nil
		}
	}
	if p.state.Debouncing && !notified && now.Before(p.debounce.due) {
		return nil
	}
	if p.device == nil || notified || !now.Before(p.nextAudit) {
		if p.device == nil && !waiting {
			p.state.Phase = RouteResolving
			p.publish()
		}
		target, err := p.resolve(i.DeviceID)
		p.nextAudit = now.Add(time.Second)
		// Audit even during cooldown. An unavailable -> ACTIVE transition
		// earns one early probe, still subject to all sliding limits.
		previousTarget := p.lastResolved
		p.lastResolved = target
		if waiting {
			if err != nil || target == previousTarget {
				return nil
			}
			p.retryAt = time.Time{}
		}
		if err != nil {
			return p.fail(err, failureReason(err))
		}
		if p.device != nil && p.device.id != target {
			p.disconnect()
			p.state.Debouncing = true
			p.state.Reason = ReasonDefaultChanged
		}
		if p.device == nil {
			if i.DeviceID == "" && !p.force && p.recovering && target != p.lastID && p.lastID != "" {
				p.state.Debouncing = true
			}
			if p.state.Debouncing && !p.debounce.stable(target, now) {
				p.state.Phase = RouteResolving
				return nil
			}
			p.state.Debouncing = false
			if !s.current(a) {
				return nil
			}
			if err := p.install(i, target, false); err != nil {
				if errors.Is(err, ErrStaleAuthorization) {
					return nil
				}
				return p.fail(err, failureReason(err))
			}
			return nil
		}
	}
	if now.Sub(p.healthySince) >= 10*time.Second {
		p.failureLevel = 0
	}
	reason, err := p.pump(a, now)
	if err != nil {
		return p.fail(err, failureReason(err))
	}
	if reason != ReasonNone {
		if reason == ReasonNoProgress || reason == ReasonInvalidPadding || reason == ReasonWriteBlocked {
			p.state.Stalls++
			p.stall = true
		}
		return p.fail(nil, reason)
	}
	return nil
}

func (p *renderSession) resolve(requested string) (string, error) {
	id, err := p.watch.resolve(requested)
	if err != nil {
		return "", err
	}
	if id == "" || (requested != "" && id != requested) {
		return "", ErrOutputDeviceUnavailable
	}
	return id, nil
}

func (p *renderSession) fail(err error, reason RouteReason) error {
	p.disconnect()
	if reason == ReasonServiceUnavailable && p.watch != nil {
		_ = p.watch.close()
		p.watch = nil
	}
	if !p.sink.managed && reason == ReasonBackendFailure {
		return err
	}
	if p.logf != nil && err != nil {
		if detail := OutputDiagnostic(err); detail != p.lastFailure {
			p.lastFailure = detail
			p.logf("audio render: default unavailable (%v)", err)
		}
	}
	p.state.Phase, p.state.Reason = RouteWaiting, reason
	level := p.failureLevel
	if reason == ReasonCircuitOpen {
		p.state.Phase = RouteFailed
		if p.state.RetryAfterMS < 15000 {
			level = 0
		}
	}
	wait := backoff(reason, level)
	if p.failureLevel < 32 {
		p.failureLevel++
	}
	p.state.RetryAfterMS = uint32(wait / time.Millisecond)
	p.retryAt = time.Now().Add(wait)
	p.recovering = true
	p.state.Debouncing = false
	p.debounce = routeDebounce{}
	return nil
}

func (p *renderSession) selectDevice(id string) error {
	s := p.sink
	if s.closing.Load() || p.ctx.Err() != nil {
		return ErrRenderClosed
	}
	if p.watch == nil {
		return ErrOutputDeviceUnavailable
	}
	if p.device != nil && p.intent.DeviceID == id {
		if _, err := p.device.probe(false); err == nil {
			return nil
		}
	}
	target, err := p.resolve(id)
	if err != nil {
		return err
	}
	i := RouteIntent{Seq: p.intent.Seq + 1, DeviceID: id}
	if i.Seq == 0 {
		return ErrStaleRoute
	}
	before := p.state
	if err = p.install(i, target, true); err != nil {
		p.state.Phase, p.state.Reason = before.Phase, before.Reason
		p.publish()
		if s.closing.Load() || p.ctx.Err() != nil {
			return ErrRenderClosed
		}
	}
	return err
}

func (p *renderSession) install(intent RouteIntent, target string, synchronous bool) error {
	s := p.sink
	a := s.auth.Load()
	if s.closing.Load() || p.ctx.Err() != nil || (s.managed && !s.current(a)) {
		return ErrStaleAuthorization
	}
	force := p.force
	p.force = false
	if !p.budget.reserve(openAttempt{at: time.Now(), target: target, retry: p.recovering && !force, stall: p.stall, force: force}) {
		return errBudget
	}
	p.state.AttemptID++
	p.state.Phase = RouteOpening
	p.publish()
	candidate, err := p.watch.prepare(target)
	if err != nil {
		p.state.RetryCount++
		return err
	}
	defer func() {
		if candidate != nil {
			_ = candidate.close()
			p.state.RetryCount++
		}
	}()
	if candidate.id != target || candidate.capacity <= 0 || candidate.channels <= 0 || candidate.rate <= 0 {
		return ErrOutputDeviceUnavailable
	}
	// Legacy mute updates during a synchronous selection have no route
	// consequences. A managed candidate is bound to the exact media barrier.
	valid := func() bool {
		if !s.managed {
			return !s.closing.Load() && p.ctx.Err() == nil
		}
		current := s.auth.Load()
		if p.ctx.Err() != nil || !s.current(current) {
			return false
		}
		return current.eligible() && current.matches(intent) && current.Barrier == a.Barrier && current.MediaEpoch == a.MediaEpoch
	}
	if !valid() {
		return ErrStaleAuthorization
	}
	p.state.Phase = RoutePriming
	p.publish()
	if err = primeCandidate(p.ctx, candidate, valid); err != nil {
		return err
	}
	verified, err := p.resolve(intent.DeviceID)
	if err != nil {
		return err
	}
	if verified != target {
		return errChanged
	}
	if !valid() {
		return ErrStaleAuthorization
	}
	p.disconnect()
	if !valid() {
		return ErrStaleAuthorization
	}
	if synchronous {
		s.mu.Lock()
		if s.closing.Load() {
			s.mu.Unlock()
			return ErrRenderClosed
		}
		next := *s.auth.Load()
		next.RouteSeq, next.RequestedID = intent.Seq, intent.DeviceID
		s.updateLegacyLocked(next)
		s.intent.Store(&intent)
		s.mu.Unlock()
		p.intent = intent
		p.state.Seq, p.state.RequestedID = intent.Seq, intent.DeviceID
	}
	current := s.auth.Load()
	if s.managed && !p.apply(current) {
		return ErrStaleAuthorization
	}
	if (p.lastID != "" || p.recovering) && time.Since(p.lastReprime) >= reprimeGap {
		if !p.reprime(current) {
			return ErrStaleAuthorization
		}
	}
	if (s.managed && !s.current(current)) || p.ctx.Err() != nil || s.closing.Load() {
		return ErrStaleAuthorization
	}
	if p.lastID != "" && target != p.lastID {
		p.state.Switches++
	}
	if p.recovering {
		p.state.Recoveries++
	}
	p.recovering, p.stall, p.state.Debouncing = false, false, false
	p.healthySince = time.Now()
	p.nextAudit = p.healthySince.Add(time.Second)
	p.retryAt = time.Time{}
	p.lastID, p.state.ActiveID, p.lastFailure = target, target, ""
	p.device, candidate = candidate, nil
	p.resetPCM()
	p.state.Generation++
	p.state.Opens = s.opens.Add(1)
	p.state.Phase, p.state.Reason = RoutePlaying, ReasonNone
	p.state.RetryCount, p.state.RetryAfterMS = 0, 0
	p.publish()
	if p.logf != nil {
		p.logf("audio render: opened (%d Hz, %d ch)", p.device.rate, p.device.channels)
	}
	return nil
}

func primeCandidate(ctx context.Context, d *renderDevice, valid func() bool) error {
	frames := min(d.capacity, max(1, d.rate/100))
	if err := d.prime(frames); err != nil {
		return err
	}
	if !valid() {
		return ErrStaleAuthorization
	}
	if err := d.start(); err != nil {
		return err
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for valid() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if !valid() {
			return ErrStaleAuthorization
		}
		sample, err := d.probe(false)
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return errStartup
		}
		if sample.PaddingValid && sample.Capacity == uint32(d.capacity) && sample.Submitted == uint64(frames) && sample.Padding < uint32(frames) {
			return nil
		}
	}
	if !valid() {
		return ErrStaleAuthorization
	}
	return errStartup
}
