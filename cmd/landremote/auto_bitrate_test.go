package main

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/rtcp"

	"landremote/internal/netadapt"
	"landremote/internal/winmedia"
)

const testVideoSSRC = 42

// A fractional 59.26 Mbps target. The fake clock also drives manual
// transitions and media callbacks.
func testAutoBitrate(now *time.Time) *autoBitrateController {
	c := &autoBitrateController{now: func() time.Time { return *now }}
	c.ResetEpoch(*now, testVideoSSRC)
	c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 2560, Height: 1600, EffectiveFPS: 120})
	return c
}

func rampedAutoBitrate(t *testing.T, now *time.Time) *autoBitrateController {
	t.Helper()
	c := testAutoBitrate(now)
	checkAutoCap(t, c, 18)
	for mbps := uint32(22); mbps <= 62; mbps += 4 {
		*now = now.Add(2 * time.Second)
		c.OnRTCP(*now, autoRR(testVideoSSRC, 0, 0))
		if mbps < 60 {
			checkAutoCap(t, c, mbps)
		}
	}
	checkAutoCap(t, c, 0)
	return c
}

func autoRR(ssrc uint32, fraction uint8, total uint32) *rtcp.ReceiverReport {
	return &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: ssrc, FractionLost: fraction, TotalLost: total}}}
}

func cleanVideoRR(sequence uint32) *rtcp.ReceiverReport {
	report := autoRR(testVideoSSRC, 0, 0)
	report.Reports[0].LastSequenceNumber = sequence
	return report
}

func checkAutoCap(t *testing.T, c *autoBitrateController, mbps uint32) {
	t.Helper()
	if got := c.Cap(); got != mbps*winmedia.Mbps {
		t.Fatalf("cap %d bps, want %d Mbps", got, mbps)
	}
}

func TestAutoBitrateStartupFeedback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		packet   rtcp.Packet
		grace    time.Duration
		wantMbps uint32
	}{
		{"loss", autoRR(testVideoSSRC, 15, 8), 500 * time.Millisecond, 12},
		{"nack", &rtcp.TransportLayerNack{MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{{LostPackets: 0xffff}}}, 500 * time.Millisecond, 15},
		{"pli", &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}, time.Second, 14},
		{"fir", &rtcp.FullIntraRequest{FIR: []rtcp.FIREntry{{SSRC: testVideoSSRC}}}, time.Second, 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := testAutoBitrate(&now)
			c.OnRTCP(now.Add(tc.grace-time.Nanosecond), tc.packet)
			checkAutoCap(t, c, 18)
			c.OnRTCP(now.Add(tc.grace), tc.packet)
			checkAutoCap(t, c, tc.wantMbps)
		})
	}
}

func TestAutoBitrateStartupRamp(t *testing.T) {
	now := time.Unix(100, 0)
	c := testAutoBitrate(&now)
	clean := autoRR(testVideoSSRC, 0, 0)
	c.OnRTCP(now.Add(1999*time.Millisecond), clean)
	checkAutoCap(t, c, 18)
	c.OnRTCP(now.Add(2*time.Second), autoRR(testVideoSSRC, 3, 0))
	checkAutoCap(t, c, 18) // no increase without a clean report
	c.OnRTCP(now.Add(3*time.Second), clean)
	checkAutoCap(t, c, 22)
	c.OnRTCP(now.Add(4999*time.Millisecond), clean)
	checkAutoCap(t, c, 22)
	c.OnRTCP(now.Add(5*time.Second), clean)
	checkAutoCap(t, c, 26)
	c.OnRTCP(now.Add(6*time.Second), autoRR(testVideoSSRC, 5, 1))
	checkAutoCap(t, c, 20)
	c.OnRTCP(now.Add(11999*time.Millisecond), clean)
	checkAutoCap(t, c, 20)
	c.OnRTCP(now.Add(12*time.Second), clean)
	checkAutoCap(t, c, 23) // loss permanently selects the cautious ramp for this epoch
	c.OnRTCP(now.Add(14*time.Second), clean)
	checkAutoCap(t, c, 23)
	c.OnRTCP(now.Add(16*time.Second), clean)
	checkAutoCap(t, c, 26)
}

func TestAutoBitrateCleanStartup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		caps          []uint32 // Mbps at 0s, 2s, 4s, ... (0 releases the cap)
	}{
		{"720p60", 1280, 720, []uint32{0}},
		{"1080p60", 1920, 1080, []uint32{0}},
		{"1600p60", 2560, 1600, []uint32{18, 26, 0}},
		{"2160p60", 3840, 2160, []uint32{18, 27, 40, 55, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := &autoBitrateController{now: func() time.Time { return now }}
			c.ResetEpoch(now, testVideoSSRC)
			c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: tc.width, Height: tc.height, EffectiveFPS: 60})
			checkAutoCap(t, c, tc.caps[0])
			// Pion normally reports once a second. Intermediate reports must
			// show delivery without causing more frequent encoder changes.
			for second := 1; second <= 2*(len(tc.caps)-1); second++ {
				now = now.Add(time.Second)
				c.OnRTCP(now, cleanVideoRR(uint32(second*1000)))
				checkAutoCap(t, c, tc.caps[second/2])
			}
			base := winmedia.TargetBitrate(tc.width, tc.height, 60)
			if got := winmedia.ResolveAutoBitrate(base, c.EncoderCap()); got != base {
				t.Fatalf("encoder target %d bps, want %d", got, base)
			}
		})
	}
}

func TestAutoBitrateStartupRequiresCleanProgress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  uint32
		middle rtcp.Packet
		last   uint32
		want   uint32
	}{
		{"idle", 100, nil, 100, 22},
		{"reordered", 100, nil, 90, 22},
		{"replayed after reordering", 100, cleanVideoRR(90), 100, 22},
		{"wrap", ^uint32(0), nil, 0, 27},
		{"other stream", 100, autoRR(73, 255, 200), 200, 27},
		{"light loss", 100, autoRR(testVideoSSRC, 1, 0), 200, 22},
		{"single nack", 100, &rtcp.TransportLayerNack{MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{{PacketID: 101}}}, 200, 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := testAutoBitrate(&now)
			c.OnRTCP(now.Add(time.Second), cleanVideoRR(tc.first))
			if tc.middle != nil {
				c.OnRTCP(now.Add(1500*time.Millisecond), tc.middle)
			}
			c.OnRTCP(now.Add(2*time.Second), cleanVideoRR(tc.last))
			checkAutoCap(t, c, tc.want)
		})
	}
}

func TestAutoBitrateCleanStartupBackoff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		packet rtcp.Packet
		want   uint32
	}{
		{"loss", autoRR(testVideoSSRC, 15, 0), 18},
		{"pli", &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}, 21},
		{"nack", &rtcp.TransportLayerNack{MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{{LostPackets: 0xffff}}}, 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := testAutoBitrate(&now)
			c.OnRTCP(now.Add(time.Second), cleanVideoRR(100))
			c.OnRTCP(now.Add(2*time.Second), cleanVideoRR(200))
			checkAutoCap(t, c, 27)
			now = now.Add(3 * time.Second)
			c.OnRTCP(now, tc.packet)
			checkAutoCap(t, c, tc.want)
			c.OnRTCP(now.Add(time.Second), cleanVideoRR(400))
			c.OnRTCP(now.Add(6*time.Second-time.Nanosecond), cleanVideoRR(500))
			checkAutoCap(t, c, tc.want)
			c.OnRTCP(now.Add(6*time.Second), cleanVideoRR(600))
			checkAutoCap(t, c, tc.want+3) // congestion permanently disables the fast probe
		})
	}
}

func TestAutoBitrateReceiverReports(t *testing.T) {
	now := time.Unix(100, 0)
	c := rampedAutoBitrate(t, &now)
	for _, tc := range []struct {
		ms       int
		fraction uint8
		total    uint32
		wantMbps uint32
	}{
		{0, 4, 0, 0},
		{1, 4, 7, 0},
		{2, 15, 120, 40}, // severe takes precedence over the delta
		{1501, 15, 130, 40},
		{1502, 5, 131, 31},
		{3002, 0, 0, 31}, // a falling counter cannot underflow
		{3003, 0, 8, 24}, // zero is a valid previous count
		{4503, 14, 10, 18},
		{6003, 15, 11, 12},
		{7503, 255, 12, 12}, // ceil(59.26 / 5)
	} {
		c.OnRTCP(now.Add(time.Duration(tc.ms)*time.Millisecond), autoRR(testVideoSSRC, tc.fraction, tc.total))
		if got := c.Cap(); got != tc.wantMbps*winmedia.Mbps {
			t.Fatalf("at %d ms: cap %d bps, want %d Mbps", tc.ms, got, tc.wantMbps)
		}
	}
}

func TestAutoBitrateVideoFeedbackOnly(t *testing.T) {
	now := time.Unix(100, 0)
	c := rampedAutoBitrate(t, &now)
	const audio = 73
	mixed := autoRR(audio, 255, 200)
	mixed.Reports = append(mixed.Reports, rtcp.ReceptionReport{SSRC: testVideoSSRC, TotalLost: 1})
	for _, packet := range []rtcp.Packet{
		mixed,
		autoRR(audio, 255, 500),
		&rtcp.TransportLayerNack{MediaSSRC: audio, Nacks: []rtcp.NackPair{{LostPackets: 0xffff}}},
		&rtcp.PictureLossIndication{MediaSSRC: audio},
		&rtcp.FullIntraRequest{FIR: []rtcp.FIREntry{{SSRC: audio}}},
	} {
		c.OnRTCP(now, packet)
		checkAutoCap(t, c, 0)
	}
	c.OnRTCP(now, autoRR(testVideoSSRC, 0, 9))
	checkAutoCap(t, c, 46)
	pli := &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}
	c.OnRTCP(now.Add(1999*time.Millisecond), pli)
	checkAutoCap(t, c, 46)
	c.OnRTCP(now.Add(2*time.Second), pli)
	checkAutoCap(t, c, 36)
	c.OnRTCP(now.Add(4*time.Second), &rtcp.FullIntraRequest{FIR: []rtcp.FIREntry{{SSRC: audio}, {SSRC: testVideoSSRC}}})
	checkAutoCap(t, c, 28)
	c.OnRTCP(now.Add(10*time.Second), autoRR(audio, 0, 500))
	checkAutoCap(t, c, 28)
}

func TestAutoBitrateSlidingNACK(t *testing.T) {
	now := time.Unix(100, 0)
	c := testAutoBitrate(&now)
	now = now.Add(500 * time.Millisecond)
	one := &rtcp.TransportLayerNack{MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{{PacketID: 1}}}
	fifteen := &rtcp.TransportLayerNack{MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{
		{PacketID: 8, LostPackets: 0x00ff}, {PacketID: 40, LostPackets: 0x001f},
	}}
	c.OnRTCP(now.Add(-time.Millisecond), one) // ignored during grace
	c.OnRTCP(now, fifteen)
	checkAutoCap(t, c, 18)
	c.OnRTCP(now.Add(time.Second), one) // the original 15 have expired
	checkAutoCap(t, c, 18)
	now = now.Add(1999 * time.Millisecond)
	c.OnRTCP(now, fifteen)
	checkAutoCap(t, c, 15)
	c.OnRTCP(now.Add(1999*time.Millisecond), &rtcp.TransportLayerNack{
		MediaSSRC: testVideoSSRC, Nacks: []rtcp.NackPair{{LostPackets: 0xffff}},
	})
	checkAutoCap(t, c, 15)
	c.OnRTCP(now.Add(2*time.Second), one)
	checkAutoCap(t, c, 12)
}

func TestAutoBitrateRecoveryAndLogging(t *testing.T) {
	now := time.Unix(100, 0)
	c := rampedAutoBitrate(t, &now)
	logs := 0
	c.logf = func(string, ...any) { logs++ }
	pli := &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}
	c.OnRTCP(now, pli)
	c.OnRTCP(now.Add(time.Second), pli) // cooldown still postpones recovery
	checkAutoCap(t, c, 47)
	for _, tc := range []struct {
		ms       int
		fraction uint8
		total    uint32
		wantMbps uint32
	}{
		{6999, 0, 0, 47},
		{7000, 3, 0, 47},
		{7001, 2, 2, 47},
		{7002, 2, 3, 50},
		{11001, 0, 3, 50},
		{11002, 0, 3, 53},
		{15002, 0, 3, 56},
		{19002, 0, 3, 59},
		{23002, 0, 3, 0},
		{27002, 0, 3, 0},
	} {
		c.OnRTCP(now.Add(time.Duration(tc.ms)*time.Millisecond), autoRR(testVideoSSRC, tc.fraction, tc.total))
		checkAutoCap(t, c, tc.wantMbps)
	}
	if logs != 6 {
		t.Fatalf("logged %d changes, want one decrease and five recovery steps", logs)
	}
}

func TestAutoBitrateManualAndEpochReset(t *testing.T) {
	now := time.Unix(100, 0)
	c := testAutoBitrate(&now)
	now = now.Add(time.Second)
	pli := &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}
	c.OnRTCP(now.Add(-time.Millisecond), pli)
	checkAutoCap(t, c, 18)
	c.OnRTCP(now, pli)
	checkAutoCap(t, c, 14)
	c.SetManual(true)
	checkAutoCap(t, c, 0)
	now = now.Add(10 * time.Second)
	c.OnRTCP(now, autoRR(testVideoSSRC, 255, 20))
	c.OnRTCP(now, pli)
	checkAutoCap(t, c, 0)
	c.SetManual(false)
	now = now.Add(999 * time.Millisecond)
	c.OnRTCP(now, pli)
	checkAutoCap(t, c, 18)
	c.SetManual(false) // reannouncing Auto must not extend grace
	now = now.Add(time.Millisecond)
	c.OnRTCP(now, autoRR(testVideoSSRC, 0, 100))
	checkAutoCap(t, c, 18)
	c.OnRTCP(now, pli)
	checkAutoCap(t, c, 14)

	// Capture continues across epochs, so no second status callback is required.
	c.ResetEpoch(now, 99)
	checkAutoCap(t, c, 18)
	c.OnRTCP(now.Add(499*time.Millisecond), autoRR(99, 15, 1))
	now = now.Add(time.Second)
	c.OnRTCP(now, pli)
	c.OnRTCP(now, autoRR(99, 0, 200))
	checkAutoCap(t, c, 18)
	c.OnRTCP(now, autoRR(99, 0, 208))
	checkAutoCap(t, c, 14)
}

func TestAutoBitrateMediaChanges(t *testing.T) {
	now := time.Unix(100, 0)
	c := &autoBitrateController{now: func() time.Time { return now }}
	c.ResetEpoch(now, testVideoSSRC)
	now = now.Add(3 * time.Second)
	severe := autoRR(testVideoSSRC, 15, 0)
	c.OnRTCP(now, severe)
	checkAutoCap(t, c, 0) // no source yet
	s := winmedia.ActiveMediaStatus{Width: 1920, Height: 1080, EffectiveFPS: 60}
	c.OnMediaStatus(s)
	now = now.Add(2 * time.Second)
	c.OnRTCP(now, severe)
	checkAutoCap(t, c, 10)
	s.BitrateBps = c.Cap()
	c.OnMediaStatus(s)
	now = now.Add(1500 * time.Millisecond)
	c.OnRTCP(now, severe)
	checkAutoCap(t, c, 6)          // bitrate-only notification did not restart grace
	s.Width, s.Height = 1440, 1440 // same pixel rate, new geometry
	c.OnMediaStatus(s)
	c.OnRTCP(now.Add(1499*time.Millisecond), severe)
	checkAutoCap(t, c, 6)
	now = now.Add(1500 * time.Millisecond)
	c.OnRTCP(now, severe)
	checkAutoCap(t, c, 4)
	s.EffectiveFPS = 120
	c.OnMediaStatus(s)
	checkAutoCap(t, c, 6) // the new 30 Mbps curve raises the floor
	c.OnRTCP(now.Add(2*time.Second), autoRR(testVideoSSRC, 0, 0))
	checkAutoCap(t, c, 6)
	c.OnRTCP(now.Add(6*time.Second), autoRR(testVideoSSRC, 0, 0))
	checkAutoCap(t, c, 8) // small bases still recover by at least 2 Mbps
	now = now.Add(7 * time.Second)
	s.EffectiveFPS = 15
	c.OnMediaStatus(s)
	checkAutoCap(t, c, 0) // the new base is already below the learned limit
}

func TestAutoBitrateEncoderCeilingBeforeMediaStatus(t *testing.T) {
	now := time.Unix(100, 0)
	c := &autoBitrateController{now: func() time.Time { return now }}
	c.ResetEpoch(now, testVideoSSRC)
	// Mirror SourceControl: every encoder open asks for the rate first and
	// then announces its actual mode. The first IDR must already be limited.
	open := func(w, h, fps int, want uint32) {
		t.Helper()
		base := winmedia.TargetBitrate(w, h, fps)
		if got := winmedia.ResolveAutoBitrate(base, c.EncoderCap()); got != want {
			t.Fatalf("%dx%d@%d opened at %d bps, want %d", w, h, fps, got, want)
		}
		c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: w, Height: h, EffectiveFPS: fps})
		if got := winmedia.ResolveAutoBitrate(base, c.Cap()); got != want {
			t.Fatalf("%dx%d@%d after status at %d bps, want %d", w, h, fps, got, want)
		}
	}
	open(2560, 1600, 120, 18*winmedia.Mbps)
	open(1920, 1080, 72, 18*winmedia.Mbps)
	checkAutoCap(t, c, 0)
	open(1920, 1080, 60, 15*winmedia.Mbps)
	checkAutoCap(t, c, 0)
	open(2560, 1600, 60, 18*winmedia.Mbps)
	for range 3 {
		now = now.Add(2 * time.Second)
		c.OnRTCP(now, autoRR(testVideoSSRC, 0, 0))
	}
	checkAutoCap(t, c, 0)
	// An uncapped higher mode retains its proven (fractional) rate.
	open(2560, 1600, 120, winmedia.TargetBitrate(2560, 1600, 60))
	c.OnRTCP(now.Add(500*time.Millisecond), autoRR(testVideoSSRC, 15, 1))
	checkAutoCap(t, c, 20)
	c.SetManual(true)
	c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 3840, Height: 2160, EffectiveFPS: 60})
	if c.EncoderCap() != 0 || c.Cap() != 0 {
		t.Fatal("auto cap active in manual mode")
	}
	c.SetManual(false)
	checkAutoCap(t, c, 18)
}

func TestAutoBitrateLearnedCapAtFractionalFloor(t *testing.T) {
	now := time.Unix(100, 0)
	c := &autoBitrateController{now: func() time.Time { return now }}
	c.ResetEpoch(now, testVideoSSRC)
	c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 1280, Height: 720, EffectiveFPS: 60})
	now = now.Add(time.Second)
	c.OnRTCP(now, &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC})
	checkAutoCap(t, c, 6)
	base := winmedia.TargetBitrate(2560, 1600, 120)
	floor := winmedia.AutoBitrateFloor(base)
	if winmedia.ResolveAutoBitrate(base, c.EncoderCap()) != floor {
		t.Fatal("larger mode did not honor its own floor")
	}
	c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 2560, Height: 1600, EffectiveFPS: 120})
	c.OnRTCP(now.Add(2*time.Second), autoRR(testVideoSSRC, 15, 1))
	if got := c.Cap(); got != floor {
		t.Fatalf("congestion raised bitrate from %d to %d", floor, got)
	}
}

func TestAutoBitrateConcurrentFeedback(t *testing.T) {
	now := time.Unix(100, 0)
	c := testAutoBitrate(&now)
	now = now.Add(time.Second)
	var workers sync.WaitGroup
	for range 32 {
		workers.Go(func() {
			c.OnRTCP(now, autoRR(testVideoSSRC, 15, 0))
		})
		workers.Go(func() {
			c.OnMediaStatus(winmedia.ActiveMediaStatus{
				Width: 2560, Height: 1600, EffectiveFPS: 120, BitrateBps: c.Cap(),
			})
		})
	}
	workers.Wait()
	checkAutoCap(t, c, 12) // a single decrease across simultaneous signals
}

func TestAutoBitrateWeakNetworkLadder(t *testing.T) {
	now := time.Unix(100, 0)
	c := &autoBitrateController{now: func() time.Time { return now }}
	c.ResetEpoch(now, testVideoSSRC)
	mode := winmedia.ActiveMediaStatus{Width: 1920, Height: 1080, EffectiveFPS: 60}
	c.OnMediaStatus(mode)
	if c.Cap() != 0 || c.TargetBitrateBps() != 15_000_000 || c.AdaptiveFPSCap() != 0 {
		t.Fatalf("healthy 1080p60: %+v", c.Telemetry())
	}
	// Without TWCC, confirm the old Auto floor is insufficient before
	// crossing it. Each subsequent threshold has its own two-second hold.
	for i, want := range []struct{ bps, fps uint32 }{
		{10_000_000, 0}, {6_000_000, 0}, {4_000_000, 0}, {4_000_000, 0},
		{2_000_000, 0}, {1_300_000, 30}, {800_000, 20}, {500_000, 15},
		{300_000, 15}, {300_000, 15},
	} {
		now = now.Add(2 * time.Second)
		c.OnRTCP(now, autoRR(testVideoSSRC, 32, uint32(i*10)))
		if c.Cap() != want.bps || c.EncoderCap() != want.bps || c.TargetBitrateBps() != want.bps || c.AdaptiveFPSCap() != want.fps {
			t.Fatalf("loss report %d: %+v, want %+v", i, c.Telemetry(), want)
		}
	}
	if s := c.Telemetry(); s.State != netadapt.StateAdaptiveSend || s.LossMilli != 125 || s.TWCCActive || !s.Congested {
		t.Fatalf("unexpected RR fallback: %+v", s)
	}

	// Mirror capture acknowledging an adaptive FPS change. A mode
	// change must not reinstate the old ceiling or cancel the FPS cap.
	mode.EffectiveFPS = 15
	c.OnMediaStatus(mode)
	if c.Cap() != 300_000 || c.AdaptiveFPSCap() != 15 {
		t.Fatalf("lost learned limit after downshift: %+v", c.Telemetry())
	}
	mode.EffectiveFPS = 60
	c.OnMediaStatus(mode)
	for second := 1; second <= 30; second++ {
		now = now.Add(time.Second)
		c.OnRTCP(now, cleanVideoRR(uint32(second*100)))
		if second < 6 && c.Cap() != 300_000 {
			t.Fatalf("early bitrate recovery after %ds: %+v", second, c.Telemetry())
		}
		// The bitrate first exceeds 800k at 11s, 1.5M at 18s and 3M at 24s.
		var want uint32
		switch {
		case second < 17:
			want = 15
		case second < 24:
			want = 20
		case second < 30:
			want = 30
		}
		if c.AdaptiveFPSCap() != want {
			t.Fatalf("recovery at %ds: %+v, want FPS cap %d", second, c.Telemetry(), want)
		}
	}
}

func TestAutoBitrateTWCCWithoutLoss(t *testing.T) {
	for _, tc := range []struct {
		name             string
		size, intervalUS int
		want             uint32
	}{
		{"queue growth", 1200, 1500, 5_000_000}, // 0.85 * 6.4 Mbps, quantized
		{"healthy", 1200, 1000, 15_000_000},
		{"static desktop", 25, 1500, 15_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := &autoBitrateController{now: func() time.Time { return now }}
			c.ResetEpoch(now, testVideoSSRC)
			c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 1920, Height: 1080, EffectiveFPS: 60})
			now = now.Add(time.Second)
			// Use real Pion feedback, including vector padding and the
			// per-report 64ms reference time. No RR or NACK is involved.
			rec := twcc.NewRecorder(7)
			for batch := range 2 {
				for i := range 100 {
					index := batch*100 + i
					seq := uint16(65500 + index)
					c.OnPacketSent(seq, tc.size, now.Add(time.Duration(index)*time.Millisecond))
					rec.Record(testVideoSSRC, seq, int64(64_000+index*tc.intervalUS))
				}
				raw, err := rtcp.Marshal(rec.BuildFeedbackPacket())
				if err != nil {
					t.Fatal(err)
				}
				d := rtcpDemux{ssrc: testVideoSSRC, direction: rtcpToHost, epoch: 1, feedback: make(chan rtcp.Packet, 4)}
				if err := d.Dispatch(raw, 1); err != nil || len(d.feedback) == 0 {
					t.Fatalf("feedback missing: %v", err)
				}
				for len(d.feedback) > 0 {
					c.OnRTCP(now.Add(time.Duration(batch+1)*150*time.Millisecond), <-d.feedback)
				}
			}
			s := c.Telemetry()
			if !s.TWCCActive || s.State != netadapt.StateAdaptiveSend || s.TargetVideoBps != tc.want || s.LossMilli != 0 {
				t.Fatalf("unexpected TWCC estimate: %+v", s)
			}
			if tc.intervalUS > 1000 && (s.DelayState != netadapt.DelayOveruse || s.TrendMsPerSec <= 0) {
				t.Fatalf("missed delay-only overuse: %+v", s)
			}
			if tc.intervalUS == 1000 && (s.Congested || s.DelayState != netadapt.DelayNormal) {
				t.Fatalf("false congestion: %+v", s)
			}
		})
	}
}
