package main

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

func decodeWindow(fps, decoded, serviceUS uint32) decodeLoadSample {
	return decodeLoadSample{
		Epoch: 1, ConfigID: 1, RecoveryID: 1, Software444: true, Visible: true,
		ElapsedMS: 1000, Received: fps, Decoded: decoded, Presented: decoded,
		ServiceSamples: decoded, ServiceP95US: serviceUS,
	}
}

func decodeStatus(fps int) winmedia.ActiveMediaStatus {
	return winmedia.ActiveMediaStatus{Codec: "hevc", Chroma: rendezvous.Chroma444, EffectiveFPS: fps, MaxFPSForRes: 120}
}

func TestDecodeLoadHysteresis(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		decoded, service, queue uint32
		windows                 int
		want                    uint32
	}{
		{"sustainable", 60, 10000, 0, 20, 0},
		{"slow without backlog", 56, 18000, 0, 20, 0},
		{"two slow windows", 56, 18000, 1, 2, 0},
		{"gradual backlog", 56, 18000, 1, 3, 50},
		{"one severe window", 24, 40000, 1, 1, 0},
		{"severe", 24, 40000, 1, 2, 24},
		{"throughput only", 36, 0, 1, 2, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeLoadPolicy{epoch: 1, negotiated: 60}
			s := decodeWindow(60, tc.decoded, tc.service)
			if tc.service == 0 {
				s.ServiceSamples = 0
			}
			s.QueueEnd = tc.queue
			for i := 1; i <= 2+tc.windows; i++ {
				now := time.Unix(int64(i), 0)
				s.WindowSeq = uint32(i)
				d.applied(42, s.WindowSeq, decodeStatus(60), now)
				d.observe(s, now, 0)
			}
			if d.cap() != tc.want || d.confirmedCap != 0 {
				t.Fatalf("requested %d, confirmed %d, want request %d", d.cap(), d.confirmedCap, tc.want)
			}
		})
	}
}

func TestDecodeLoadIgnoresInvalidAndInsufficientWindows(t *testing.T) {
	for name, change := range map[string]func(*decodeLoadSample){
		"hidden":       func(s *decodeLoadSample) { s.Visible = false },
		"hardware":     func(s *decodeLoadSample) { s.Software444 = false },
		"recovering":   func(s *decodeLoadSample) { s.Recovering = true },
		"lost input":   func(s *decodeLoadSample) { s.Received = 20 },
		"static":       func(s *decodeLoadSample) { s.Presented = 0 },
		"bad queue":    func(s *decodeLoadSample) { s.QueueEnd = 17 },
		"bad time":     func(s *decodeLoadSample) { s.ElapsedMS = 0 },
		"old epoch":    func(s *decodeLoadSample) { s.Epoch = 2 },
		"old config":   func(s *decodeLoadSample) { s.ConfigID = 0 },
		"old recovery": func(s *decodeLoadSample) { s.RecoveryID = 0 },
		"replay":       func(s *decodeLoadSample) { s.WindowSeq = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			d := decodeLoadPolicy{epoch: 1}
			s := decodeWindow(60, 24, 40000)
			s.QueueEnd = 2
			for i := uint32(1); i <= 10; i++ {
				now := time.Unix(int64(i), 0)
				d.applied(42, i, decodeStatus(60), now)
				s.WindowSeq = i
				if i > 1 {
					change(&s)
				}
				d.observe(s, now, 60)
			}
			if d.pending != nil || d.confirmedCap != 0 {
				t.Fatalf("unexpected cap %d", d.cap())
			}
		})
	}
}

func TestDecodeLoadRecoveryAndRollback(t *testing.T) {
	d := decodeLoadPolicy{epoch: 1, confirmedCap: 30}
	s := decodeWindow(30, 30, 12500)
	now := time.Unix(100, 0)
	for i := uint32(1); i <= 14; i++ {
		now = now.Add(time.Second)
		s.WindowSeq = i
		d.applied(42, i, decodeStatus(30), now)
		d.observe(s, now, 59)
		if i < 14 && d.pending != nil {
			t.Fatal("trial before twelve healthy windows")
		}
	}
	if d.cap() != 40 {
		t.Fatalf("trial cap = %d, want one step up", d.cap())
	}
	d.sent(42, now)
	d.applied(42, 15, decodeStatus(40), now.Add(time.Second))
	d.applied(42, 16, decodeStatus(40), now.Add(2*time.Second))
	if d.confirmedCap != 40 {
		t.Fatal("trial failed to converge")
	}
	s = decodeWindow(40, 18, 50000)
	s.QueueEnd = 3
	for i := uint32(1); i <= 2; i++ {
		at := now.Add(time.Duration(i+2) * time.Second)
		s.WindowSeq = 14 + i
		d.applied(42, 16+i, decodeStatus(40), at)
		d.observe(s, at, 59)
	}
	if d.cap() != 30 || d.nextUp.Before(now.Add(34*time.Second)) {
		t.Fatalf("failed trial did not roll back with cooldown: %+v", d)
	}
}

func TestDecodeLoadFloorAndExactRecovery(t *testing.T) {
	for _, fps := range []uint32{15, 17, 23, 24} {
		d := decodeLoadPolicy{epoch: 1}
		s := decodeWindow(fps, 6, 150000)
		s.QueueEnd = 1
		for i := uint32(1); i <= 5; i++ {
			now := time.Unix(int64(i), 0)
			s.WindowSeq = i
			d.applied(42, i, decodeStatus(int(fps)), now)
			d.observe(s, now, fps)
		}
		if d.pending != nil || !d.limited {
			t.Fatalf("minimum %d FPS must hold the connection without another adjustment", fps)
		}
	}
	d := decodeLoadPolicy{epoch: 1, confirmedCap: 50}
	s := decodeWindow(50, 50, 10000)
	for i := uint32(1); i <= 14; i++ {
		now := time.Unix(int64(i), 0)
		s.WindowSeq = i
		d.applied(42, i, decodeStatus(50), now)
		d.observe(s, now, 59)
	}
	if d.pending == nil || d.pending.target != 59 || d.cap() != 0 {
		t.Fatalf("failed to release cap at exact user ceiling: %+v", d.pending)
	}
}

func TestDecodeLoadRequiresSentAndConvergedLRMS(t *testing.T) {
	d := decodeLoadPolicy{epoch: 1, confirmedCap: 24}
	now := time.Unix(100, 0)
	d.applied(42, 1, decodeStatus(24), now)
	d.request(now, 30, 30, false)
	d.applied(42, 2, decodeStatus(30), now)
	d.sent(42, now)
	d.applied(99, 3, decodeStatus(30), now.Add(time.Second))
	d.applied(42, 2, decodeStatus(30), now.Add(time.Second))
	d.applied(42, 3, decodeStatus(30), now)
	if d.pending == nil || d.pending.matches != 0 {
		t.Fatal("unsent, stale or wrong SSRC report counted")
	}
	d.applied(42, 4, decodeStatus(30), now.Add(time.Second))
	d.applied(42, 5, decodeStatus(24), now.Add(2*time.Second))
	d.sent(42, now.Add(2*time.Second))
	if got := d.tick(now.Add(3*time.Second), 60); got != "apply_timeout" || d.cap() != 24 {
		t.Fatalf("expected timeout and rollback, got %s %+v", got, d)
	}
	now = now.Add(time.Minute)
	d.request(now, 30, 30, false)
	d.sent(42, now)
	d.applied(42, 6, decodeStatus(24), now.Add(time.Second))
	d.applied(42, 7, decodeStatus(24), now.Add(2*time.Second))
	d.tick(now.Add(3*time.Second), 60)
	if d.failures != 2 || d.confirmedCap != 24 {
		t.Fatal("unchanged 24 FPS must not confirm an increase to 30")
	}
}

func TestDecodeLoadMissingReports(t *testing.T) {
	now := time.Unix(100, 0)
	d := decodeLoadPolicy{epoch: 1, lastSample: now, confirmedCap: 30, healthy: 11}
	d.applied(42, 1, decodeStatus(30), now)
	d.tick(now.Add(4*time.Second), 59)
	if d.healthy != 0 || d.cap() != 30 {
		t.Fatal("missing windows must freeze policy")
	}
	d.tick(now.Add(15*time.Second), 59)
	if d.cap() != 0 || d.pending == nil || d.pending.target != 59 {
		t.Fatal("expired load did not restore original request")
	}
	if got := d.tick(now.Add(18*time.Second), 59); got != "apply_unknown" || d.cap() != 0 {
		t.Fatalf("unconfirmed restore: %s, cap %d", got, d.cap())
	}
}

func TestDecodeLoadPreferenceAndEpoch(t *testing.T) {
	p := newVideoPreference(0, nil)
	c := defaultPeerMediaConfig()
	c.BitrateMbps, c.AudioBitrateKbps, c.FPSCap = 23, 96, 59
	p.setMedia(c)
	ch := make(chan decodeLoadSample)
	source := func(uint64) <-chan decodeLoadSample { return ch }
	f := rendezvous.VideoFormat{Codec: "hevc", Chroma: rendezvous.Chroma444, BitDepth: 8, MaxFPS: 120}
	if p.beginDecodeLoad(1, 42, f, nil) != nil || p.beginDecodeLoad(1, 42, rendezvous.BaselineH264VideoFormat(), source) != nil || p.load != nil {
		t.Fatal("legacy or unreported decoder activated load policy")
	}
	if p.beginDecodeLoad(1, 42, f, source) != ch {
		t.Fatal("no local load input")
	}
	s := decodeWindow(59, 24, 40000)
	s.QueueEnd = 1
	now := time.Unix(100, 0)
	for i := uint32(1); i <= 4; i++ {
		now = now.Add(time.Second)
		s.WindowSeq = i
		p.decodeApplied(42, i, decodeStatus(59), now)
		p.observeDecodeLoad(s, now)
	}
	p.load.sent(42, now)
	p.decodeApplied(42, 5, decodeStatus(24), now.Add(time.Second))
	p.decodeApplied(42, 6, decodeStatus(24), now.Add(2*time.Second))
	checkFPS := func(want uint32) {
		t.Helper()
		data := p.packets(42)[1].(*rtcp.ApplicationDefined).Data
		if p.current() != 23*winmedia.Mbps || data[4] != byte(want) || data[5] != 0 || data[6] != 0 || data[7] != 96 {
			t.Fatalf("LRMP %v, bitrate %d, want FPS %d", data, p.current(), want)
		}
	}
	checkFPS(24)
	p.load.request(now.Add(3*time.Second), 30, 30, false)
	p.setDecodeCap(p.load.cap())
	checkFPS(30)
	for _, fps := range []uint32{15, 17, 23, 59, 75, 119, 165, 240} {
		c.FPSCap = fps
		p.setMedia(c)
		checkFPS(min(fps, 24))
		if p.load.pending != nil {
			t.Fatal("user edit retained pending adjustment")
		}
	}
	c.FPSCap = 0
	p.setMedia(c)
	p.setRefresh(119)
	checkFPS(24)
	p.endDecodeLoad()
	checkFPS(119)
	p.setRefresh(0)
	checkFPS(0)
	p.beginDecodeLoad(2, 51, f, source)
	p.observeDecodeLoad(s, now)
	if p.load.window != 0 || p.decodeCap != 0 {
		t.Fatal("reconnected epoch inherited old load")
	}
}
