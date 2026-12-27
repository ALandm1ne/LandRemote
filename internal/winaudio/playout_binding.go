package winaudio

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"time"

	"landremote/internal/audio"
)

type QueueTelemetry interface {
	Telemetry() audio.TelemetrySnapshot
}

type PlayoutBinding struct {
	Epoch, Generation uint64
	Queue             QueueTelemetry
}

// A binding is immutable after publication. The render owner is the only
// producer of native writes and the only receiver of changes.
type playoutChange struct {
	old, next *PlayoutBinding
	result    chan error
}

type playoutState struct {
	binding  atomic.Pointer[PlayoutBinding]
	required atomic.Bool
	changes  chan playoutChange
	serial   chan struct{}
	// Protected by RenderSink.mu. No driver call runs under the lock.
	lastGeneration uint64
	writing        bool
	status         PlayoutStatus
}

type PlayoutStatus struct {
	Epoch, Generation, EndpointGeneration uint64
	LastSubmit                            time.Time
	Bound, Failed                         bool
	UncertainTailSamples, ClippedSamples  uint64
	// Last known hardware padding plus successful writes at each teardown.
	// This upper bound is separate from unconfirmed software submissions.
	QueuedFramesAtStop uint64
}

func (s *RenderSink) PlayoutStatus() PlayoutStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.playout.status
	b := s.playout.binding.Load()
	st.Bound = b != nil && b.Generation != 0 && !s.closing.Load()
	if st.Bound {
		st.Epoch, st.Generation = b.Epoch, b.Generation
	}
	return st
}

func nilQueue(q QueueTelemetry) bool {
	if q == nil {
		return true
	}
	v := reflect.ValueOf(q)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// RequirePlayoutBinding closes the initial unbound gate before the first grant.
// Legacy renderers may operate with no queue, in which case drift is zero.
func (s *RenderSink) RequirePlayoutBinding() {
	s.playout.required.Store(true)
}

func (s *RenderSink) SetJitterBuffer(j *audio.JitterBuffer) {
	s.SetQueueTelemetry(j, 0, 0)
}

func (s *RenderSink) SetQueueTelemetry(source QueueTelemetry, epoch, generation uint64) {
	if epoch != 0 || generation != 0 {
		if nilQueue(source) {
			_ = s.RevokePlayout(context.Background(), generation)
		} else {
			_ = s.BindPlayout(context.Background(), PlayoutBinding{epoch, generation, source})
		}
		return
	}
	// Compatibility telemetry cannot replace or grant a protected binding.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.managed || s.playout.required.Load() || s.closing.Load() {
		return
	}
	if nilQueue(source) {
		s.playout.binding.Store(nil)
	} else {
		s.playout.binding.Store(&PlayoutBinding{Queue: source})
	}
}

func (s *RenderSink) Telemetry() (t audio.TelemetrySnapshot) {
	if b := s.playout.binding.Load(); b != nil {
		t = b.Queue.Telemetry()
		if !s.validBinding(b, s.auth.Load()) {
			t = audio.TelemetrySnapshot{}
		}
	}
	r := s.RouteSnapshot()
	t.ActiveDeviceID, t.DeviceSwitches, t.DeviceFallbacks = r.ActiveID, r.Switches, r.Fallbacks
	return t
}

func (s *RenderSink) validBinding(b *PlayoutBinding, a *PlaybackAuthorization) bool {
	if s.closing.Load() || s.playout.binding.Load() != b {
		return false
	}
	if b == nil || b.Generation == 0 {
		return !s.playout.required.Load()
	}
	return !s.managed || (a != nil && a.MediaAllowed && !a.Closing && b.Epoch == a.MediaEpoch)
}

func (s *RenderSink) BindPlayout(ctx context.Context, binding PlayoutBinding) error {
	if binding.Epoch == 0 || binding.Generation == 0 || nilQueue(binding.Queue) {
		return ErrStaleAuthorization
	}
	return s.changePlayout(ctx, &binding, binding.Generation)
}

func (s *RenderSink) RevokePlayout(ctx context.Context, generation uint64) error {
	if generation == 0 {
		return ErrStaleAuthorization
	}
	return s.changePlayout(ctx, nil, generation)
}

func (s *RenderSink) sealPlayout(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playout.binding.Store(nil)
	if s.control != nil && s.cancel != nil {
		s.isolateLocked()
	} else {
		s.closing.Store(true)
	}
	return err
}

func (s *RenderSink) changePlayout(parent context.Context, next *PlayoutBinding, generation uint64) error {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		if next == nil {
			return s.sealPlayout(err)
		}
		return err
	}
	q := &s.playout
	if q.serial != nil {
		select {
		case q.serial <- struct{}{}:
			defer func() { <-q.serial }()
		case <-s.done:
			return ErrRenderClosed
		case <-ctx.Done():
			return s.sealPlayout(ctx.Err())
		}
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		if next == nil && s.done != nil {
			select {
			case <-s.done:
			case <-ctx.Done():
				return s.sealPlayout(ctx.Err())
			}
		}
		return ErrRenderClosed
	}
	old := q.binding.Load()
	if next != nil {
		if generation <= q.lastGeneration || !s.canBind(next) {
			s.mu.Unlock()
			return ErrStaleAuthorization
		}
	} else if (old != nil && old.Generation != generation) || generation < q.lastGeneration {
		s.mu.Unlock()
		return ErrStaleAuthorization
	}
	q.required.Store(true)
	q.lastGeneration = generation
	q.binding.Store(nil)
	q.status.LastSubmit = time.Time{}
	q.status.EndpointGeneration = 0
	q.status.Failed = false
	if q.changes == nil {
		// A callback-driven sink without an owner has no COM or pending PCM.
		q.binding.Store(next)
		s.mu.Unlock()
		return nil
	}
	if s.control != nil {
		s.control.publish(0, false)
	}
	s.mu.Unlock()

	change := playoutChange{old: old, next: next, result: make(chan error, 1)}
	select {
	case q.changes <- change:
		select {
		case err := <-change.result:
			return err
		case <-s.done:
			return ErrRenderClosed
		case <-ctx.Done():
			return s.sealPlayout(ctx.Err())
		}
	case <-s.done:
		return ErrRenderClosed
	case <-ctx.Done():
		return s.sealPlayout(ctx.Err())
	}
}

func (s *RenderSink) canBind(b *PlayoutBinding) bool {
	a := s.auth.Load()
	return !s.managed || (a != nil && !a.Closing && a.MediaAllowed && a.MediaEpoch == b.Epoch)
}

func (p *renderSession) applyPlayout(c playoutChange) error {
	s := p.sink
	// This runs between pump calls on the same locked thread. Every write
	// registered before invalidation has now left ReleaseBuffer.
	if c.old != nil || c.next == nil {
		p.disconnect()
		if q := c.old.inventory(); q != nil {
			q.ResetPlayout()
		}
		p.state.Phase = RouteIdle
		p.publish()
		if a := s.auth.Load(); s.managed && !p.reprime(a) {
			return ErrStaleAuthorization
		}
	} else {
		p.resetPCM()
	}
	if c.next == nil {
		return nil
	}
	// A grant and the owner's wake can arrive in either order. Consume
	// the barrier before the reader is allowed to enqueue its first packet.
	// Only apply acknowledges the route. Until then, current and beginWrite
	// continue rejecting pulls and submissions to the previous endpoint.
	if a := s.auth.Load(); s.managed && !p.prepareMedia(a) {
		return ErrStaleAuthorization
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() || !s.canBind(c.next) {
		return ErrStaleAuthorization
	}
	s.control.publish(s.fence, false)
	s.playout.binding.Store(c.next)
	return nil
}

// beginWrite and changePlayout share the linearization point. The owner
// never holds the gate across a callback, GetBuffer or ReleaseBuffer.
func (s *RenderSink) beginWrite(a *PlaybackAuthorization, b *PlayoutBinding) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.playout.writing || !s.validBinding(b, a) || s.auth.Load() != a || s.fence != a.Revision || !a.matches(*s.intent.Load()) {
		return false
	}
	s.playout.writing = true
	return true
}

func (s *RenderSink) finishWrite(a *PlaybackAuthorization, b *PlayoutBinding, endpoint uint64, n int, flags uint32, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playout.writing = false
	st := &s.playout.status
	if err != nil && !errors.Is(err, errAgain) {
		var detail *endpointError
		uncertain := !errors.Is(err, errWriteRejected)
		if errors.As(err, &detail) {
			uncertain = detail.stage == "release_buffer"
		}
		if uncertain {
			st.UncertainTailSamples += uint64(n)
		}
	}
	if !s.validBinding(b, a) || s.auth.Load() != a || s.fence != a.Revision {
		return
	}
	if err == nil && flags&5 == 1 {
		st.LastSubmit, st.EndpointGeneration, st.Failed = time.Now(), endpoint, false
	} else if err != nil && !errors.Is(err, errAgain) {
		st.Failed = true
	}
}

type playoutInventory interface {
	AdvancePlayout(int)
	ResetPlayout()
	DiscardPrefetch()
	PlayoutUnavailable()
}

func (b *PlayoutBinding) inventory() playoutInventory {
	if b == nil || b.Generation == 0 {
		return nil
	}
	q, _ := b.Queue.(playoutInventory)
	return q
}

func (p *renderSession) checkUnavailable(now time.Time) {
	if p.resume && !p.canResume() {
		p.discardPCM(true)
	}
	if p.device != nil || now.Before(p.nextUnavailable) {
		return
	}
	if q := p.sink.playout.binding.Load().inventory(); q != nil {
		q.PlayoutUnavailable()
	}
	p.nextUnavailable = now.Add(audio.FrameDuration)
}
