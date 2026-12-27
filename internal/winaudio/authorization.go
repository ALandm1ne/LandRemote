package winaudio

import (
	"errors"
	"time"
)

// The controller publishes immutable values. Revision also fences writes that
// have already crossed into WASAPI. Barrier invalidates decoder history even
// when intermediate changes (for example mute/unmute) were coalesced.
type PlaybackAuthorization struct {
	Revision, Barrier, MediaEpoch, RouteSeq                          uint64
	RequestedID                                                      string
	MediaAllowed, SessionAllowed, PreferenceVerified, Closing, Muted bool
	Volume                                                           uint32
}

type FrameIdentity struct {
	Revision, Barrier, MediaEpoch, RouteSeq, Generation uint64
	PulledAt                                            time.Time
}

type FrameKind uint8

const (
	FrameSilence FrameKind = iota
	FrameDecoded
	FrameFEC
	FramePLC
)

type PulledFrame struct {
	Identity FrameIdentity
	Kind     FrameKind
	HavePCM  bool
}

type PlaybackInitState uint8

const (
	PlaybackNotNegotiated PlaybackInitState = iota
	PlaybackUnsupported
	PlaybackDecoderUnavailable
	PlaybackStarting
	PlaybackManaged
	PlaybackBackendFailed
	PlaybackInjected
	PlaybackClosing
	PlaybackClosed
)

func (a *PlaybackAuthorization) eligible() bool {
	return a != nil && !a.Closing && a.MediaAllowed && a.SessionAllowed && a.PreferenceVerified
}

func (a *PlaybackAuthorization) audible() bool {
	return a.eligible() && !a.Muted && a.Volume > 0
}

func (a *PlaybackAuthorization) matches(i RouteIntent) bool {
	return a != nil && a.RouteSeq == i.Seq && a.RequestedID == i.DeviceID
}

func (id FrameIdentity) matches(a *PlaybackAuthorization, generation uint64) bool {
	return a != nil && id.Revision == a.Revision && id.Barrier == a.Barrier &&
		id.MediaEpoch == a.MediaEpoch && id.RouteSeq == a.RouteSeq && id.Generation == generation
}

var ErrStaleAuthorization = errors.New("audio: stale playback authorization")

// InvalidateAuthorization is the first half of an external controller update.
// Call before publishing the new snapshot, even if the owner is in a driver
// call. NotifyAuthorization completes the update after publication.
func (s *RenderSink) InvalidateAuthorization(revision uint64, closing bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.control == nil || s.closing.Load() {
		return ErrRenderClosed
	}
	if revision <= s.fence {
		return ErrStaleAuthorization
	}
	s.fence = revision
	s.requestedAt = time.Now()
	s.control.publish(revision, closing)
	return nil
}

func (s *RenderSink) NotifyAuthorization(revision, barrier uint64) error {
	if !s.managed {
		return ErrUnavailable
	}
	a := s.opts.Authorization()
	if a == nil || a.Revision != revision || a.Barrier != barrier {
		return ErrStaleAuthorization
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.control == nil || s.closing.Load() {
		return ErrRenderClosed
	}
	old := s.auth.Load()
	if revision < s.fence || barrier < old.Barrier || (revision == old.Revision && *old != *a) {
		return ErrStaleAuthorization
	}
	// A notification may also come from a producer with no in-flight writes.
	// Never let delayed notifications roll the native fence backwards.
	if revision > s.fence {
		s.requestedAt = time.Now()
		s.control.publish(revision, a.Closing)
		s.fence = revision
	}
	s.auth.Store(a)
	signal(s.wake)
	signal(s.changed)
	return nil
}

// The same native fence protects the synchronous compatibility API.
func (s *RenderSink) updateLegacyLocked(next PlaybackAuthorization) {
	next.Revision++
	next.Barrier++
	if next.Revision == 0 || next.Barrier == 0 {
		s.closeLocked()
		return
	}
	s.fence = next.Revision
	s.control.publish(next.Revision, false)
	s.auth.Store(&next)
	signal(s.wake)
}

func (s *RenderSink) SetMuted(muted bool) {
	if s.managed {
		if s.opts.SetMuted != nil {
			s.opts.SetMuted(muted)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() || s.muted.Load().Muted == muted {
		return
	}
	if current := s.auth.Load(); current != nil {
		next := *current
		next.Muted = muted
		s.updateLegacyLocked(next)
	}
	s.muted.Set(muted)
}

// A pull may run concurrently with control, network, and session changes.
// Reject a partially published transaction on either side of the callback.
func (s *RenderSink) current(a *PlaybackAuthorization) bool {
	if a == nil || s.closing.Load() || s.auth.Load() != a {
		return false
	}
	if s.managed {
		live := s.opts.Authorization()
		if live == nil || *live != *a {
			return false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fence == a.Revision && !s.closing.Load() && s.auth.Load() == a && a.matches(*s.intent.Load())
}
