package clientcore

import (
	"context"
	"crypto/ed25519"
	"errors"
	"math"
	"sync"
	"time"

	"landremote/internal/media"
)

const (
	maxDwell    = 50 * time.Millisecond
	pliInterval = 500 * time.Millisecond
)

type receivedAU struct {
	au       media.AccessUnit
	sps      media.H264SPS
	at       time.Time
	recovery bool
}

// The ingress worker never waits on the decoder. wake is an edge hint,
// not a queue of additional packets.
type receiveQueue struct {
	mu       sync.Mutex
	slots    [2]receivedAU
	n, bytes int
	decoding bool
	wake     chan struct{}

	// Only the stream worker manages PLI timing.
	lastPLI  time.Time
	sentPLI  bool
	retryPLI <-chan time.Time
}

func (q *receiveQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *receiveQueue) dropLocked() {
	q.slots = [2]receivedAU{}
	q.n, q.bytes = 0, 0
	q.decoding = false
}

func (q *receiveQueue) drop() {
	q.mu.Lock()
	q.dropLocked()
	q.mu.Unlock()
	q.signal()
}

func (q *receiveQueue) push(u receivedAU) {
	q.mu.Lock()
	size := len(u.au.Data)
	if size == 0 || size > media.MaxAU || q.n == len(q.slots) || q.bytes+size > media.MaxAU {
		q.dropLocked()
	}
	if size > 0 && size <= media.MaxAU && (q.decoding || u.au.Keyframe) {
		u.recovery = !q.decoding
		q.slots[q.n] = u
		q.n++
		q.bytes += size
		q.decoding = true
	}
	q.mu.Unlock()
	q.signal()
}

func (q *receiveQueue) pop(now time.Time) (u receivedAU, ok, pli bool) {
	q.mu.Lock()
	if q.n > 0 {
		u = q.slots[0]
		dwell := now.Sub(u.at)
		if dwell < 0 || !u.recovery && dwell > maxDwell {
			q.dropLocked()
		} else {
			q.slots[0], q.slots[1] = q.slots[1], receivedAU{}
			q.n--
			q.bytes -= len(u.au.Data)
			ok = true
		}
	}
	switch {
	case q.decoding:
		q.retryPLI = nil
	case !q.sentPLI || now.Sub(q.lastPLI) >= pliInterval:
		q.lastPLI, q.sentPLI, q.retryPLI = now, true, nil
		pli = true
	case q.retryPLI == nil:
		// A dropped recovery IDR may be the last packet until we request
		// another. Recheck at the throttle boundary even on a quiet link.
		q.retryPLI = time.After(pliInterval - now.Sub(q.lastPLI))
	}
	more := q.n > 0
	q.mu.Unlock()
	if more {
		q.signal()
	}
	return
}

func (s *Session) receive(ctx context.Context, units <-chan media.AccessUnit, b DecodeBudget, q *receiveQueue) error {
	clock := s.runtime.ports.Clock
	start := clock.Now()
	var rtp media.Clock90k
	var seq uint64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case raw, ok := <-units:
			if !ok {
				return ErrClosed
			}
			now := clock.Now()
			if len(raw.Data) == 0 {
				q.drop()
				continue
			}
			if uint64(len(raw.Data)) > uint64(b.MaxAU) {
				return ErrBudget
			}
			clean, tag, tagged, err := media.ExtractFrameTag(raw.Data)
			if err != nil {
				return err
			}
			clean, geometry, hasGeometry, err := media.ExtractSourceGeometry(clean)
			if err != nil {
				return err
			}
			if s.control != nil && tagged && !hasGeometry {
				return media.ErrSourceGeometry
			}
			sps, key, err := media.ValidateH264AU(clean, b)
			if err != nil {
				return err
			}
			if key && (s.control == nil || s.control.display == nil) && (sps.Width > b.MaxWidth || sps.Height > b.MaxHeight) {
				return ErrBudget
			}
			seq, err = nextCounter(seq)
			if err != nil {
				return err
			}
			au := media.AccessUnit{ID: media.AUIdentity{Epoch: s.epoch, Seq: seq}, Data: clean, Tag: tag, Tagged: tagged,
				RawRTP90k: raw.RawRTP90k, ContinuousPTS: rtp.Unwrap(raw.RawRTP90k), Keyframe: key,
				ReceivedNS: now.UnixNano(), CaptureNS: raw.CaptureNS, MonoRecvNS: now.Sub(start).Nanoseconds()}
			if hasGeometry {
				au.SourceGeometry = &geometry
			}
			q.push(receivedAU{au: au, at: now, sps: sps})
		}
	}
}

func (s *Session) configure(c VideoConfig, b DecodeBudget, events <-chan ViewerEvent) error {
	if err := s.transition(Configuring); err != nil {
		return err
	}
	s.presentation.reset()
	s.req.Sink.Reset(c.Epoch)
	if err := s.req.Sink.Configure(s.ctx, c, b); err != nil {
		return err
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-timer.C:
			return context.DeadlineExceeded
		case event := <-events:
			ack := event.Ack
			if ack == nil || event.Present3 != nil || event.Present != nil || !ack.OK || ack.ConfigID != c.ConfigID || ack.Epoch != c.Epoch {
				if s.retiredDisplayEvent(event) {
					continue
				}
				return ErrNegotiation
			}
			return s.transition(AwaitPresent)
		}
	}
}

func (s *Session) stream(peer Peer, b DecodeBudget, pub ed25519.PublicKey) error {
	if err := s.transition(AwaitIDR); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	q := &receiveQueue{wake: make(chan struct{}, 1)}
	stopped := make(chan error, 1)
	go func() { defer close(stopped); stopped <- s.receive(ctx, peer.Units(), b, q) }()
	defer func() { cancel(); <-stopped }()
	var notifications <-chan ControlEvent
	var displayChanged <-chan struct{}
	if c := s.control; c != nil {
		notifications = c.events
		if c.display != nil {
			displayChanged = c.display.changed
		}
		done := make(chan struct{})
		go func() { defer close(done); c.run(ctx) }()
		defer func() { c.fence(); cancel(); <-done }()
	}
	events := s.req.Sink.Events()
	incoming := s.runtime.ports.Signal.Incoming()
	clock := s.runtime.ports.Clock
	var config VideoConfig
	var previous media.H264SPS
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-stopped:
			return err
		case <-deadline.C:
			return context.DeadlineExceeded
		case <-displayChanged:
			s.control.mu.Lock()
			switching := s.control.display.switching
			s.control.mu.Unlock()
			if switching {
				// Capture release plus the bounded host topology operation.
				deadline.Reset(20 * time.Second)
			} else {
				deadline.Reset(5 * time.Second)
			}
		case e := <-notifications:
			s.emit(e)
		case msg, ok := <-incoming:
			if !ok {
				return ErrClosed
			}
			if msg.From == s.req.PeerID && msg.Envelope.SessionID == s.id {
				if err := s.verify(msg, pub); err != nil {
					return err
				}
				// A live desktop SID has no renegotiation or path migration.
				if s.control != nil {
					return ErrNegotiation
				}
			}
		case event, ok := <-events:
			if !ok {
				return ErrClosed
			}
			if s.control != nil {
				if event.Ack != nil && s.retiredDisplayEvent(event) {
					continue
				}
				if event.Present3 == nil || event.Ack != nil || event.Present != nil {
					return ErrNegotiation
				}
				if err := s.control.present(*event.Present3); errors.Is(err, errDisplayFrame) {
					continue
				} else if err != nil {
					return err
				}
				if err := s.transition(Streaming); err != nil {
					return err
				}
				deadline.Reset(5 * time.Second)
				continue
			}
			if event.Present == nil || event.Ack != nil {
				return ErrNegotiation
			}
			if _, err := s.presentation.Present(*event.Present, clock.Now()); err == nil {
				if err = s.transition(Streaming); err != nil {
					return err
				}
				deadline.Reset(5 * time.Second)
			}
		case <-q.retryPLI:
			q.retryPLI = nil
			q.signal()
		case <-q.wake:
			u, ok, pli := q.pop(clock.Now())
			if pli {
				if err := peer.RequestPLI(ctx); err != nil {
					return err
				}
			}
			if !ok {
				continue
			}
			au := u.au
			changed := au.Keyframe && u.sps != previous
			if s.control != nil {
				var err error
				changed, err = s.control.planFrame(au, config.ConfigID, changed)
				if errors.Is(err, errDisplayFrame) {
					q.drop()
					continue
				}
				if err != nil {
					return err
				}
			}
			if changed {
				if config.ConfigID == math.MaxUint32 {
					return ErrRetired
				}
				au.ID.ConfigID = config.ConfigID + 1
				config = configFor(au.ID, u.sps, b)
				if err := s.configure(config, b, events); err != nil {
					return err
				}
				deadline.Reset(3 * time.Second)
				previous = u.sps
			}
			au.ID.ConfigID = config.ConfigID
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Keep the acknowledged config, but leave time to decode and
			// present even the first IDR against its original arrival.
			if dwell := clock.Now().Sub(u.at); dwell < 0 || dwell > maxDwell {
				q.drop()
				continue
			}
			if s.control != nil {
				g, err := s.control.geometry(au, config)
				if errors.Is(err, errDisplayFrame) {
					q.drop()
					continue
				}
				if err != nil {
					return err
				}
				au.SourceGeometry = &g
				s.emit(ControlEvent{Event: "frame_geometry", AUSeq: au.ID.Seq, ConfigID: au.ID.ConfigID, Geometry: g, Provisional: !g.Valid()})
			}
			public := au
			public.SourceGeometry = nil
			public.Tag = media.FrameTag{}
			if err := s.req.Sink.Submit(public); err != nil {
				if !errors.Is(err, ErrOverloaded) {
					return err
				}
				q.drop()
				continue
			}
			s.presentation.record(au, u.at, config.VisibleW, config.VisibleH)
		}
	}
}
