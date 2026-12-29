package main

import (
	"context"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/media"
	"landremote/internal/winmedia"
)

const sourceStale = 750 * time.Millisecond

type mobileSource struct {
	mu       sync.Mutex
	epoch    uint64
	geometry media.SourceGeometry
	observed time.Time
	revoked  bool
}

func (s *mobileSource) observe(g media.SourceGeometry, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked || !g.Valid() {
		return
	}
	if !s.observed.IsZero() && (s.geometry != g || at.Sub(s.observed) >= sourceStale) {
		s.revoked = true
		return
	}
	if !at.Before(s.observed) {
		s.observed, s.geometry = at, g
	}
}
func (s *mobileSource) revoke() { s.mu.Lock(); s.revoked = true; s.mu.Unlock() }
func (s *mobileSource) current() media.SourceGeometry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.geometry
}
func (s *mobileSource) reply(now time.Time, seq uint32) media.SourceLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.geometry
	l := media.SourceLease{MediaEpoch: s.epoch, SourceRevision: g.SourceRevision, DisplayRevision: g.DisplayRevision, ProbeSeq: seq, State: media.LeaseRunning}
	if !s.observed.IsZero() && (now.Before(s.observed) || now.Sub(s.observed) >= sourceStale) {
		s.revoked = true
	}
	if s.revoked {
		l.State = media.LeaseRevoked
	} else if !g.Valid() {
		l.State = media.LeaseRebuilding
	}
	return l
}
func (h *pairedHostInput) observeSource() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hasRect && h.geometry.Valid() && !h.revoked {
		h.observedSource = h.now()
		if h.mobile != nil {
			h.mobile.source.observe(h.geometry, h.observedSource)
		}
	}
}
func (h *pairedHostInput) frameGeometry(tag winmedia.FrameTag) (media.SourceGeometry, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.mobile
	if m == nil || m.execution.Closed() || !h.access.allows(h.access.evidence) || m.inputEpoch.Load() != tag.Epoch || m.source.reply(m.now(), 1).State != media.LeaseRunning {
		return media.SourceGeometry{}, false
	}
	return m.source.current(), true
}
func (h *pairedHostInput) selectedGeometry(kind hostaccess.Desktop, video input.Rect, owner input.CursorOwner, capture input.Rect, w, hgt int) error {
	if kind != hostaccess.UserDesktop || capture.Width <= 0 || capture.Height <= 0 || video.X < 0 || video.Y < 0 || w <= 0 || hgt <= 0 {
		return winmedia.ErrOrdinaryDesktopUnavailable
	}
	g := media.SourceGeometry{CaptureX: capture.X, CaptureY: capture.Y, CaptureW: uint32(capture.Width), CaptureH: uint32(capture.Height), EncodedW: uint32(w), EncodedH: uint32(hgt), VideoX: uint32(video.X), VideoY: uint32(video.Y), VideoW: uint32(video.Width), VideoH: uint32(video.Height)}
	return h.selectCapture(kind, video, owner, g)
}

func (m *mobileGeneration) run(ctx context.Context, h *pairedHostInput, probes <-chan rtcp.Packet, ssrc uint32, write func([]rtcp.Packet) error, fail func(error)) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	defer m.revoke()
	sendLease := func(l media.SourceLease) error {
		data, err := media.EncodeSourceLease(l)
		if err != nil {
			return err
		}
		return write([]rtcp.Packet{&rtcp.ApplicationDefined{SSRC: ssrc, Name: "LRLS", Data: data}})
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !m.route() || h.refreshAccess() != hostOrdinaryDesktop || m.execution.Closed() || m.source.reply(m.now(), 1).State == media.LeaseRevoked {
				m.revoke()
				if m.route() {
					_ = sendLease(m.source.reply(m.now(), 0))
				}
				fail(input.ErrPaused)
				return
			}
			if c, ok := m.foreground.issue(); ok && m.sendGuard(c) != nil {
				fail(input.ErrPaused)
				return
			}
		case packet := <-probes:
			p, ok := packet.(*rtcp.ApplicationDefined)
			if !ok {
				continue
			}
			q, err := media.DecodeSourceLease(p.Data)
			if err != nil || q.MediaEpoch != m.source.epoch || q.State != media.LeaseQuery {
				continue
			}
			if !m.route() {
				fail(input.ErrPaused)
				return
			}
			if m.execution.Closed() {
				m.source.revoke()
			}
			if err = sendLease(m.source.reply(m.now(), q.ProbeSeq)); err != nil {
				fail(err)
				return
			}
		}
	}
}
