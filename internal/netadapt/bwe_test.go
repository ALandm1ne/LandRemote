package netadapt

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestCapSteps(t *testing.T) {
	const base = 4_250_000
	for bps, want := range map[uint32]uint32{
		0: 300_000, 299_999: 300_000, 399_999: 300_000, 500_001: 500_000,
		1_000_000: 1_000_000, 1_999_999: 1_900_000, 2_000_000: 2_000_000,
		3_300_000: 3_000_000, base - 1: 4_000_000, base: 0, base + 1: 0,
	} {
		if got := boundedCap(bps, base); got != want {
			t.Errorf("boundedCap(%d, %d) = %d, want %d", bps, base, got, want)
		}
	}
}

func TestFPSLadderHysteresis(t *testing.T) {
	for _, tc := range []struct {
		width, height, fps int
		bps, want          uint32
	}{
		{1920, 1080, 60, 3_000_000, 30},
		{1080, 1920, 60, 1_500_000, 20},
		{2560, 1600, 60, 800_000, 15},
		{1280, 720, 60, 1_500_001, 0},
		{1280, 720, 60, 1_500_000, 30},
		{1280, 720, 60, 600_001, 30},
		{1280, 720, 60, 600_000, 15},
		{1280, 720, 24, 1_500_000, 24},
		{1280, 720, 12, 300_000, 0},
	} {
		mode := Mode{Width: tc.width, Height: tc.height, FPS: tc.fps, BaseBps: 8 * mbps}
		var l fpsLadder
		check := func(ms int64, cap uint32, clean bool, want uint32) {
			t.Helper()
			l.update(time.UnixMilli(100_000+ms), mode, cap, clean)
			if l.cap != want {
				t.Fatalf("%+v at %dms: got %d FPS, want %d", tc, ms, l.cap, want)
			}
		}
		check(0, tc.bps, false, 0)
		check(1999, tc.bps, false, 0)
		check(2000, tc.bps, false, tc.want)
		check(3000, 0, true, tc.want)
		check(8999, 0, false, tc.want) // re-arm the clean hold
		check(9000, 0, true, tc.want)
		check(14999, 0, true, tc.want)
		check(15000, 0, true, 0)
	}
}

func newTestController(now time.Time) *Controller {
	c := new(Controller)
	c.ResetEpoch(now, 42)
	c.SetMode(now, Mode{Width: 1920, Height: 1080, FPS: 60, BaseBps: 15 * mbps, LegacyFloorBps: 4 * mbps}, 0)
	return c
}

func TestControllerPauseAndResume(t *testing.T) {
	start := time.Unix(100, 0)
	c := newTestController(start)
	var now, floorAt time.Time
	for batch := range 14 {
		// 50% loss with 10ms between surviving sends and 12ms
		// between arrivals. Move both clocks across reports.
		seq := uint16(batch * 100)
		p := twccRun(seq, 50, int64(batch)*600_000, 12_000)
		p.MediaSSRC, p.PacketStatusCount, p.PacketChunks = 42, 100, nil
		for i := range 100 {
			at := start.Add(time.Duration(batch*100+i) * 5 * time.Millisecond)
			c.OnPacketSent(seq+uint16(i), 1000, at)
			p.PacketChunks = append(p.PacketChunks, &rtcp.RunLengthChunk{
				RunLength: 1, PacketStatusSymbol: uint16(1 - i%2),
			})
		}
		now = start.Add(time.Duration(batch+1) * 600 * time.Millisecond)
		c.OnRTCP(now, p)
		s := c.Telemetry()
		if s.LossMilli < 490 || s.LossMilli > 510 || s.DelayState != DelayOveruse || !s.Congested {
			t.Fatalf("batch %d: %+v", batch, s)
		}
		if s.TargetVideoBps == MinAdaptiveBitrateBps && floorAt.IsZero() {
			floorAt = now
		}
		wantPause := !floorAt.IsZero() && now.Sub(floorAt) >= 2*time.Second
		if (s.State == StateAdaptivePause) != wantPause || c.EncoderCap() < MinAdaptiveBitrateBps {
			t.Fatalf("batch %d: %+v, want pause=%t", batch, s, wantPause)
		}
	}
	if c.Telemetry().State != StateAdaptivePause {
		t.Fatal("never paused")
	}
	// Paused media cannot supply new transport sequence numbers.
	rr := &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: 42}}}
	c.OnRTCP(now.Add(5999*time.Millisecond), rr)
	if c.Telemetry().State != StateAdaptivePause {
		t.Fatal("premature resume")
	}
	c.OnRTCP(now.Add(6*time.Second), rr)
	if s := c.Telemetry(); s.State != StateAdaptiveSend || s.TWCCActive || s.TargetVideoBps != MinAdaptiveBitrateBps {
		t.Fatalf("resume did not retain the floor: %+v", s)
	}
}

func TestControllerFeedbackEpoch(t *testing.T) {
	now := time.Unix(100, 0)
	c := newTestController(now)
	now = now.Add(time.Second)
	c.OnPacketSent(123, 800, now)
	p := twccRun(123, 1, 0, 0)
	p.MediaSSRC = 39
	c.OnRTCP(now, p)
	if c.Telemetry().TWCCActive {
		t.Fatal("accepted another SSRC")
	}
	p.MediaSSRC = 42
	c.OnRTCP(now, p)
	if !c.Telemetry().TWCCActive {
		t.Fatal("missing valid feedback")
	}
	if c.TelemetryAt(now.Add(feedbackTimeout)).TWCCActive {
		t.Fatal("idle TWCC remained active")
	}
	c.OnPacketSent(124, 800, now)
	c.ResetEpoch(now.Add(time.Second), 99)
	p.MediaSSRC, p.BaseSequenceNumber = 99, 124
	c.OnRTCP(now.Add(2*time.Second), p)
	if s := c.Telemetry(); s.TWCCActive || s.State != StateLegacyAuto {
		t.Fatalf("carried send history across epochs: %+v", s)
	}
	c.SetManual(now.Add(3*time.Second), true)
	c.SetMode(now.Add(3*time.Second), c.mode, 5*mbps)
	c.OnPacketSent(124, 800, now.Add(4*time.Second))
	c.OnRTCP(now.Add(4*time.Second), p)
	if s := c.Telemetry(); s.State != StateManual || s.TargetVideoBps != 5*mbps ||
		s.AdaptiveFPSCap != 0 || s.TWCCActive || c.EncoderCap() != 0 {
		t.Fatalf("manual mode retained automatic limits: %+v", s)
	}
}

func TestControllerApplicationLimitedLoss(t *testing.T) {
	start := time.Unix(100, 0)
	c := newTestController(start)
	now := start.Add(time.Second)
	for i := range 20 {
		c.OnPacketSent(uint16(i), 50, now.Add(time.Duration(i)*10*time.Millisecond))
	}
	p := twccRun(0, 20, 0, 11_000)
	p.MediaSSRC = 42
	now = now.Add(250 * time.Millisecond)
	c.OnRTCP(now, p)
	if s := c.Telemetry(); s.DelayState != DelayOveruse || s.TargetVideoBps != 15*mbps {
		t.Fatalf("sparse delivery collapsed the estimate: %+v", s)
	}
	c.OnRTCP(now, &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: 42, FractionLost: 20}}})
	if c.TargetBitrateBps() != 10*mbps {
		t.Fatalf("sparse TWCC suppressed receiver loss: %+v", c.Telemetry())
	}
	c.OnPacketSent(20, 1000, now.Add(7*time.Second))
	if s := c.Telemetry(); s.TWCCActive || s.Congested {
		t.Fatalf("stale feedback: %+v", s)
	}
}

func TestControllerRRDiagnostics(t *testing.T) {
	now := time.Unix(100, 0)
	c := newTestController(now)
	now = now.Add(time.Second)
	// 250ms elapsed since the sender report, 125ms at the receiver.
	lsr := uint32(now.Unix()+2208988800)<<16 - 16384
	r := rtcp.ReceptionReport{SSRC: 42, LastSenderReport: lsr, Delay: 8192}
	c.OnRTCP(now, &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{r}})
	r.TotalLost = 0xffffff // -1 after a duplicate packet
	c.OnRTCP(now, &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{r}})
	if s := c.Telemetry(); s.RTTMs != 125 || s.Congested || c.Cap() != 0 {
		t.Fatalf("unexpected RR diagnostics: %+v", s)
	}
}

func TestControllerConcurrentCallbacks(t *testing.T) {
	now := time.Unix(100, 0)
	c := newTestController(now)
	at := now.Add(time.Second)
	if n := testing.AllocsPerRun(100, func() { c.OnPacketSent(123, 1000, at) }); n != 0 {
		t.Fatalf("send allocations = %v", n)
	}
	p := twccRun(0, 32, 0, 5000)
	p.MediaSSRC = 42
	var workers sync.WaitGroup
	for i := range 128 {
		workers.Go(func() { c.OnPacketSent(uint16(i), 1200, at) })
		workers.Go(func() { c.OnRTCP(at, p) })
		workers.Go(func() { c.SetManual(at, i%2 == 0) })
		workers.Go(func() { c.ResetEpoch(at, 42) })
		workers.Go(func() {
			c.Cap()
			c.TargetBitrateBps()
			c.EncoderCap()
			c.AdaptiveFPSCap()
			c.Telemetry()
		})
	}
	workers.Wait()
}
