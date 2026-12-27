package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

type epochAudioCapture func(context.Context, winaudio.CaptureConfig) (winaudio.CaptureStats, error)

func adaptAudioCapture(legacy captureAudio) epochAudioCapture {
	if legacy == nil {
		return nil
	}
	return func(ctx context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
		// The legacy fixture has no Prepare/Start split. Model its start
		// boundary here, without holding a ticket for the whole callback.
		if err := cfg.Hooks.AuthorizeStart(); err != nil {
			return winaudio.CaptureStats{}, err
		}
		leave, ok := cfg.Hooks.EnterStart()
		if !ok {
			return winaudio.CaptureStats{}, context.Canceled
		}
		leave()
		if err := cfg.Hooks.ValidateAfterStart(); err != nil {
			return winaudio.CaptureStats{}, err
		}
		return winaudio.CaptureStats{}, legacy(ctx, cfg.Logf, cfg.Hooks.OnSamples)
	}
}

// A nonzero GapFrames is a pure advancement, never a prefix on a PCM frame.
type epochAudioItem struct {
	Generation uint64
	Frame      [audio.FrameFloats]float32
	Silent     bool
	GapFrames  uint64
	queuedAt   time.Time
}

const maxAudioBacklog = 100 * time.Millisecond

// The capture owner only copies PCM and updates the ring. The mutex never
// spans Start, Opus, RTP, cancellation callbacks, or a wait for the writer.
type epochAudioSender struct {
	ctx        context.Context
	cancel     context.CancelFunc
	generation uint64
	wake       chan struct{}
	mu         sync.Mutex
	stopped    bool
	policy     HostAudioAuthorizer
	grant      *hostAudioGrant
	gate       *audioCommitGate
	items      [4]epochAudioItem
	head, size int
}

func newPendingAudioSender(parent context.Context) *epochAudioSender {
	ctx, cancel := context.WithCancel(parent)
	return &epochAudioSender{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
}

// Only called by the verified path owner, after final SDP and unique
// binding proof. A concurrent Unbind may cancel us even during Acquire.
func (s *epochAudioSender) runAuthorized(a *sessionAudio, policy HostAudioAuthorizer, epoch uint64, track *audioTrack, capture epochAudioCapture, bitrate *atomic.Uint32, logLine func(string)) {
	if s.ctx.Err() != nil || !track.bound(epoch) || a.denied.Load() {
		return
	}
	g, err := policy.Acquire(s.ctx, a.ceiling, epoch)
	if err != nil || !g.valid() || g.Ceiling != a.ceiling || g.Epoch != epoch {
		if g != nil {
			policy.Revoke(g, "invalid")
		}
		if s.ctx.Err() == nil {
			a.denied.Store(true)
		}
		return
	}
	gate := g.lease.gate
	s.mu.Lock()
	if s.stopped || s.ctx.Err() != nil || a.denied.Load() || !gate.attach() {
		s.mu.Unlock()
		policy.Revoke(g, audioEpochEnded)
		<-g.lease.done
		if gate.reason != audioEpochEnded {
			a.denied.Store(true)
		}
		return
	}
	s.policy, s.grant, s.gate, s.generation = policy, g, gate, g.GrantGeneration
	s.mu.Unlock()
	stopped := make(chan struct{})
	go func() {
		<-g.Revoked
		s.revoke()
		close(stopped)
	}()
	if track.bound(epoch) && policy.CheckActive(g) == nil {
		s.run(track, capture, bitrate, logLine)
	}
	s.revoke()
	gate.nativeClosed()
	<-stopped
	<-g.lease.done
	if gate.reason != audioEpochEnded {
		a.denied.Store(true)
	}
}

func (s *epochAudioSender) activeLocked() bool {
	return s.generation != 0 && !s.stopped && s.ctx.Err() == nil && s.gate.active()
}

func (s *epochAudioSender) check() error {
	s.mu.Lock()
	ok := s.activeLocked()
	s.mu.Unlock()
	if !ok {
		return context.Canceled
	}
	return s.policy.CheckActive(s.grant)
}

func (s *epochAudioSender) authorizeStart() error {
	if err := s.check(); err != nil {
		return err
	}
	return s.policy.AuthorizeStart(s.grant)
}

func (s *epochAudioSender) validateStart() error {
	if err := s.check(); err != nil {
		return err
	}
	return s.policy.ValidateAfterStart(s.grant)
}

func (s *epochAudioSender) revoke() {
	s.mu.Lock()
	if !s.stopped {
		if s.gate != nil {
			s.gate.beginRevoke(audioEpochEnded)
		}
		s.stopped = true
		clear(s.items[:])
		s.head, s.size = 0, 0
		policy, grant := s.policy, s.grant
		s.mu.Unlock()
		s.cancel()
		if policy != nil {
			policy.Revoke(grant, audioEpochEnded)
		}
		return
	}
	s.mu.Unlock()
}

func (s *epochAudioSender) samples(pcm []float32, silent bool) error {
	if len(pcm) != audio.FrameFloats {
		return errors.New("audio: invalid capture frame")
	}
	leave, ok := s.gate.TryEnter(commitRead, s.generation)
	if !ok {
		return context.Canceled
	}
	defer leave()
	return s.enqueue(pcm, silent, 0)
}

func (s *epochAudioSender) gap(n uint64) error {
	if n == 0 {
		return s.check()
	}
	return s.enqueue(nil, false, n)
}

var errGapOverflow = errors.New("audio: unrepresentable capture gap")

func (s *epochAudioSender) enqueue(pcm []float32, silent bool, gap uint64) error {
	leave, ok := s.gate.TryEnter(commitEnqueue, s.generation)
	if !ok {
		return context.Canceled
	}
	defer leave()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.activeLocked() {
		return context.Canceled
	}
	if gap > 0 && s.size > 0 {
		last := &s.items[(s.head+s.size-1)%len(s.items)]
		if last.GapFrames > 0 {
			if gap > math.MaxUint64-last.GapFrames {
				return errGapOverflow
			}
			last.GapFrames += gap
			return nil
		}
	}
	if s.size == len(s.items) {
		// Keep the newest PCM. Collapse the two oldest uncommitted
		// intervals in place, before every retained frame.
		oldest := &s.items[s.head]
		next := (s.head + 1) % len(s.items)
		a, b := max(1, oldest.GapFrames), max(1, s.items[next].GapFrames)
		if a > math.MaxUint64-b {
			return errGapOverflow
		}
		*oldest = epochAudioItem{}
		s.items[next] = epochAudioItem{Generation: s.generation, GapFrames: a + b}
		s.head, s.size = next, s.size-1
	}
	item := &s.items[(s.head+s.size)%len(s.items)]
	item.Generation, item.GapFrames, item.Silent = s.generation, gap, silent
	if gap == 0 {
		item.queuedAt = time.Now()
		copy(item.Frame[:], pcm)
	}
	s.size++
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

func (s *epochAudioSender) take(out *epochAudioItem) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.size == 0 || !s.activeLocked() {
		return false
	}
	*out = s.items[s.head]
	s.items[s.head] = epochAudioItem{}
	s.head, s.size = (s.head+1)%len(s.items), s.size-1
	return true
}

type epochAudioTrack interface {
	advanceSilence(uint32)
	write([]byte, uint32) error
}

// The sole writer owns the codec, DTX history and RTP clock for this epoch,
// including across device reopens. No queued PCM survives a revocation.
type epochAudioWriter struct {
	sender       *epochAudioSender
	track        epochAudioTrack
	encoder      *audio.Encoder
	bitrate      *atomic.Uint32
	silentFrames uint64
	packet       [opusPayloadBudget]byte
}

func (w *epochAudioWriter) advance(n uint64) error {
	leave, ok := w.sender.gate.TryEnter(commitGap, w.sender.generation)
	if !ok {
		return context.Canceled
	}
	defer leave()
	w.silentFrames += min(n, math.MaxUint64-w.silentFrames)
	w.track.advanceSilence(uint32(n * audio.FrameSamples))
	return nil
}

func (w *epochAudioWriter) send(item *epochAudioItem) error {
	if item.Generation != w.sender.generation {
		return context.Canceled
	}
	if item.GapFrames > 0 || time.Since(item.queuedAt) > maxAudioBacklog {
		return w.advance(max(1, item.GapFrames))
	}
	if item.Silent && w.silentFrames >= 5 {
		return w.advance(1)
	}
	leave, ok := w.sender.gate.TryEnter(commitEncode, item.Generation)
	if !ok {
		return context.Canceled
	}
	if w.bitrate != nil {
		bps := int(w.bitrate.Load())
		if bps >= audio.MinBitrate && bps <= audio.MaxBitrate && bps != w.encoder.Bitrate() {
			if err := w.encoder.SetBitrate(bps); err != nil {
				leave()
				return err
			}
		}
	}
	n, err := w.encoder.Encode(item.Frame[:], w.packet[:])
	leave()
	if err != nil {
		return err
	}
	// Revocation during Encode must still prevent Packetize/WriteRTP.
	if time.Since(item.queuedAt) > maxAudioBacklog {
		return w.advance(1)
	}
	leave, ok = w.sender.gate.TryEnter(commitWriteRTP, item.Generation)
	if !ok {
		return context.Canceled
	}
	defer leave()
	if item.Silent {
		w.silentFrames++
	} else {
		w.silentFrames = 0
	}
	return w.track.write(w.packet[:n], audio.FrameSamples)
}

func (w *epochAudioWriter) run() error {
	defer w.encoder.Reset()
	defer clear(w.packet[:])
	var item epochAudioItem
	for {
		select {
		case <-w.sender.ctx.Done():
			return nil
		case <-w.sender.wake:
			for w.sender.take(&item) {
				err := w.send(&item)
				item = epochAudioItem{}
				if err != nil {
					return err
				}
			}
		}
	}
}

func (s *epochAudioSender) run(track epochAudioTrack, capture epochAudioCapture, bitrate *atomic.Uint32, logLine func(string)) {
	if s.check() != nil {
		return
	}
	encoder, err := audio.NewEncoder(audio.DefaultBitrate)
	if err != nil {
		s.revoke()
		logLine("audio: encoder unavailable")
		return
	}
	writer := epochAudioWriter{sender: s, track: track, encoder: encoder, bitrate: bitrate}
	done := make(chan error, 1)
	go func() {
		err := writer.run()
		s.revoke()
		done <- err
	}()
	cfg := winaudio.CaptureConfig{
		Backend: winaudio.CaptureBackendEndpoint,
		Logf:    audioEndpointLog(logLine),
		Hooks: winaudio.CaptureHooks{
			AuthorizeStart:     s.authorizeStart,
			EnterStart:         func() (func(), bool) { return s.gate.TryEnter(commitStart, s.generation) },
			ValidateAfterStart: s.validateStart,
			CheckActive:        s.check, OnSamples: s.samples, OnGap: s.gap,
		},
	}
	if capture == nil {
		_, err = cfg.Run(s.ctx)
	} else {
		_, err = capture(s.ctx, cfg)
	}
	s.revoke()
	writeErr := <-done
	if (err != nil && !errors.Is(err, context.Canceled)) || (writeErr != nil && !errors.Is(writeErr, context.Canceled)) {
		logLine("audio: capture or encode stopped")
	}
}
