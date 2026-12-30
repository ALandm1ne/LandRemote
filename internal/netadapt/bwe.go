// Package netadapt estimates a video budget from transport and receiver
// feedback. Callers supply times from one clock for the whole media epoch.
package netadapt

import (
	"sync"
	"time"

	"github.com/pion/rtcp"
)

type State uint8

const (
	StateLegacyAuto State = iota
	StateAdaptiveSend
	StateAdaptivePause
	StateManual
)

type DelayState uint8

const (
	DelayNormal DelayState = iota
	DelayOveruse
	DelayUnderuse
)

type Telemetry struct {
	State          State
	DelayState     DelayState
	EstimatedBps   uint32
	TargetVideoBps uint32
	AdaptiveFPSCap uint32
	LossMilli      uint32
	RTTMs          uint32
	TrendMsPerSec  float64
	Congested      bool
	TWCCActive     bool
}

// CapChange lets the caller log a transition after releasing the media lock.
type CapChange struct {
	Before, After, BaseBps uint32
}

// Controller is safe for concurrent capture, send and feedback callbacks.
// Its zero value starts in Auto without a source.
type Controller struct {
	mu               sync.Mutex
	mode             Mode
	videoSSRC        uint32
	manual           bool
	manualBps        uint32
	capBps, estimate uint32
	adaptive, paused bool

	modeSince, lastDecrease, lastCongestion, lastIncrease time.Time
	floorPressure, collapseSince                          time.Time
	ladder                                                fpsLadder

	rr                               receiverReports
	nacks                            nackWindow
	twcc                             twccEstimator
	sample                           twccSample
	lastSend, lastTWCC, lastFeedback time.Time
}

func (c *Controller) Cap() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.capBps
}

// EncoderCap also bounds the first IDR of a larger mode. Capture asks for
// this before announcing its geometry. A pause is a separate send decision.
func (c *Controller) EncoderCap() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.encoderCap()
}

func (c *Controller) encoderCap() uint32 {
	if c.manual || c.capBps != 0 {
		return c.capBps
	}
	if !c.lastCongestion.IsZero() && c.mode.BaseBps != 0 {
		return c.mode.BaseBps
	}
	return max(startupBitrate, c.mode.BaseBps)
}

func (c *Controller) target() uint32 {
	if c.manual {
		return c.manualBps
	}
	if c.capBps != 0 {
		return c.capBps
	}
	return c.mode.BaseBps
}

func (c *Controller) TargetBitrateBps() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.target()
}

func (c *Controller) AdaptiveFPSCap() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ladder.cap
}

const feedbackTimeout = 1500 * time.Millisecond

func (c *Controller) twccActive(now time.Time) bool {
	return !c.lastTWCC.IsZero() && now.Sub(c.lastTWCC) < feedbackTimeout
}

// Telemetry returns a snapshot as of the latest send or feedback event.
func (c *Controller) Telemetry() Telemetry {
	return c.TelemetryAt(time.Time{})
}

// TelemetryAt also ages out stale measurements while the transport is idle.
func (c *Controller) TelemetryAt(now time.Time) Telemetry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastFeedback.After(now) {
		now = c.lastFeedback
	}
	if c.lastSend.After(now) {
		now = c.lastSend
	}
	t := Telemetry{
		EstimatedBps: c.estimate, TargetVideoBps: c.target(), AdaptiveFPSCap: c.ladder.cap,
		RTTMs: c.rr.rttMs, LossMilli: c.rr.lossMilli, TWCCActive: c.twccActive(now),
		Congested: !c.lastCongestion.IsZero() && now.Sub(c.lastCongestion) < 6*time.Second,
	}
	if t.TWCCActive {
		t.DelayState, t.TrendMsPerSec, t.LossMilli = c.sample.delay, c.sample.trend, c.sample.lossMilli
	}
	switch {
	case c.manual:
		t.State = StateManual
	case c.paused:
		t.State = StateAdaptivePause
		t.Congested = true
	case c.adaptive || t.TWCCActive:
		t.State = StateAdaptiveSend
	}
	return t
}

func (c *Controller) startMode(now time.Time, ceiling uint32) {
	c.modeSince, c.lastSend, c.lastFeedback = now, now, now
	c.rr, c.nacks = receiverReports{}, nackWindow{}
	c.twcc, c.sample, c.lastTWCC = twccEstimator{}, twccSample{}, time.Time{}
	c.floorPressure, c.collapseSince = time.Time{}, time.Time{}
	c.capBps = 0
	if !c.manual && ceiling < c.mode.BaseBps {
		if !c.adaptive {
			ceiling = max(ceiling, c.mode.LegacyFloorBps)
		}
		if ceiling < c.mode.BaseBps {
			c.capBps = max(MinAdaptiveBitrateBps, ceiling)
		}
	}
	c.estimate = c.target()
	if c.manual {
		c.estimate = 0
	}
}

func (c *Controller) reset(now time.Time) {
	c.adaptive, c.paused, c.manualBps = false, false, 0
	c.ladder = fpsLadder{}
	c.lastDecrease, c.lastCongestion, c.lastIncrease = time.Time{}, time.Time{}, time.Time{}
	c.startMode(now, startupBitrate)
}

func (c *Controller) ResetEpoch(now time.Time, videoSSRC uint32) CapChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.capBps
	c.videoSSRC = videoSSRC
	c.reset(now)
	return CapChange{old, c.capBps, c.mode.BaseBps}
}

func (c *Controller) SetManual(now time.Time, manual bool) CapChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.capBps
	if c.manual != manual {
		c.manual = manual
		c.reset(now)
	}
	return CapChange{old, c.capBps, c.mode.BaseBps}
}

// SetMode ignores bitrate-only notifications in Auto. Feeding the applied
// encoder rate back into the source curve would make a low cap permanent.
func (c *Controller) SetMode(now time.Time, mode Mode, appliedBps uint32) CapChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.capBps
	if c.manual {
		c.manualBps = appliedBps
	}
	if mode != c.mode {
		ceiling := c.encoderCap()
		if c.mode.Width != mode.Width || c.mode.Height != mode.Height || mode.FPS < 15 {
			c.ladder = fpsLadder{}
		} else if c.ladder.cap > uint32(mode.FPS) {
			c.ladder.cap = uint32(mode.FPS)
		}
		c.mode = mode
		c.startMode(now, ceiling)
	}
	return CapChange{old, c.capBps, c.mode.BaseBps}
}

// OnPacketSent never stalls the RTP writer behind feedback parsing. A
// missing local record is excluded from both delivery and loss accounting.
func (c *Controller) OnPacketSent(seq uint16, bytes int, at time.Time) {
	if !c.mu.TryLock() {
		return
	}
	if !c.manual && !at.Before(c.modeSince) {
		c.twcc.sent(seq, bytes, at)
		if at.After(c.lastSend) {
			c.lastSend = at
		}
	}
	c.mu.Unlock()
}

func percent(bps uint32, n uint64) uint32 {
	return uint32(uint64(bps) * n / 100)
}

// All congestion signals share a cooldown. A signal within the cooldown
// still defers recovery. A legacy peer needs two spaced loss events at its
// old floor before we give up the desktop-detail floor for this epoch.
func (c *Controller) decrease(now time.Time, requested uint32, cooldown time.Duration, loss bool) {
	c.lastCongestion = now
	// A limited sender may have no trustworthy lower delivery estimate.
	// Leave the cooldown available for an independent loss signal.
	rate := c.target()
	if requested >= rate {
		return
	}
	if !c.lastDecrease.IsZero() && now.Sub(c.lastDecrease) < cooldown {
		return
	}
	c.lastDecrease = now
	if !c.adaptive && c.mode.LegacyFloorBps > 0 {
		floor := (c.mode.LegacyFloorBps + mbps - 1) / mbps * mbps
		if loss && rate <= floor {
			if !c.floorPressure.IsZero() && now.Sub(c.floorPressure) <= 4*time.Second {
				c.adaptive = true
			}
			c.floorPressure = now
		}
		if !c.adaptive {
			requested = max(floor, requested)
		}
	}
	if next := boundedCap(requested, c.mode.BaseBps); next != 0 && next < rate {
		c.capBps = next
		c.estimate = max(MinAdaptiveBitrateBps, requested)
	}
}

func (c *Controller) recover(now time.Time, progress bool) {
	if c.capBps == 0 || c.twccActive(now) && c.sample.delay == DelayOveruse {
		return
	}
	step := uint32(4 * mbps)
	if c.lastCongestion.IsZero() {
		if now.Sub(c.modeSince) < 2*time.Second || now.Sub(c.lastIncrease) < 2*time.Second {
			return
		}
		if progress {
			// Clean startup probes are limited to a quarter of the target
			// and half of the current cap, in whole Mbps.
			quarter := (c.mode.BaseBps + 4*mbps - 1) / (4 * mbps)
			step = max(step, min(quarter, c.capBps/(2*mbps))*mbps)
		}
	} else {
		if now.Sub(c.lastCongestion) < 6*time.Second {
			return
		}
		if c.adaptive {
			if !progress || now.Sub(c.lastIncrease) < time.Second {
				return
			}
			step = mbps
			if c.capBps < 2*mbps {
				step = 100_000
			}
		} else {
			if now.Sub(c.lastIncrease) < 4*time.Second {
				return
			}
			step = max(2, (c.mode.BaseBps/20+mbps/2)/mbps) * mbps
		}
	}
	c.paused = false
	c.capBps = boundedCap(c.capBps+step, c.mode.BaseBps)
	c.estimate, c.lastIncrease = c.target(), now
}

func (c *Controller) transportFeedback(now time.Time, s twccSample) bool {
	c.sample, c.lastTWCC = s, now
	if now.Sub(c.modeSince) < 500*time.Millisecond {
		return false
	}
	rate := c.target()
	loaded := s.sentBps >= percent(rate, 60)
	loss := s.packets >= 20 && s.lossMilli >= 20
	overuse := s.delay == DelayOveruse
	if overuse || loss {
		c.adaptive = true
		next := rate
		if overuse && loaded && s.ackedBps > 0 {
			next = percent(s.ackedBps, 85)
		} else if overuse && s.sentBps >= MinAdaptiveBitrateBps {
			// A sparse desktop may send far below capacity. Respond to
			// persistent queue growth without treating demand as capacity.
			next = percent(rate, 90)
		}
		if loss {
			if s.lossMilli >= 60 {
				next = min(next, percent(rate, 68))
			} else {
				next = min(next, percent(rate, 78))
			}
		}
		c.decrease(now, next, 500*time.Millisecond, loss)
		return false
	}
	clean := s.received && s.lossMilli <= 10
	if clean && loaded {
		c.recover(now, true)
	}
	return clean
}

// Pause requires contemporaneous evidence of severe loss AND growing
// delay at the minimum send rate. Keep the positive cap for encoder APIs.
func (c *Controller) checkCollapse(now time.Time) {
	severe := c.sample.lossMilli > 300 || (now.Sub(c.rr.at) < feedbackTimeout && c.rr.lossMilli > 300)
	if !c.twccActive(now) || c.sample.delay != DelayOveruse || !severe || c.target() != MinAdaptiveBitrateBps {
		c.collapseSince = time.Time{}
		return
	}
	if c.collapseSince.IsZero() || now.Sub(c.lastFeedback) >= feedbackTimeout {
		c.collapseSince = now
	} else if now.Sub(c.collapseSince) >= 2*time.Second {
		c.paused = true
	}
}

func (c *Controller) OnRTCP(now time.Time, packet rtcp.Packet) CapChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.capBps
	if !c.manual && c.mode.BaseBps != 0 && !now.Before(c.lastFeedback) {
		if accepted, clean := c.process(now, packet); accepted {
			c.checkCollapse(now)
			c.lastFeedback = now
			c.ladder.update(now, c.mode, c.capBps, clean)
		}
	}
	return CapChange{old, c.capBps, c.mode.BaseBps}
}
