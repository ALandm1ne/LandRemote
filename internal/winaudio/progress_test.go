package winaudio

import (
	"testing"
	"time"
)

func TestRouteConsumptionWatchdog(t *testing.T) {
	queued := progressSample{
		At: time.Unix(1, 0), Generation: 7, Rate: 48000,
		Capacity: 3840, Padding: 3840, Submitted: 3840, PaddingValid: true,
		ClockPosition: 5000, ClockFrequency: 10_000_000, ClockValid: true,
		WantPlayback: true,
	}
	check := func(t *testing.T, w *progressWatchdog, s progressSample, want RouteReason) {
		t.Helper()
		if got := w.observe(s); got != want {
			t.Fatalf("at %v: reason %d, want %d for %+v", s.At.Sub(queued.At), got, want, s)
		}
	}

	t.Run("constant padding with successful writes", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		for i := range 600 {
			s.Submitted += 4800
			check(t, &w, s, ReasonNone)
			if w.suspect() || w.interval() != 100*time.Millisecond || (i > 0 && w.clockTrusted()) {
				t.Fatal("constant P with growing W is healthy, despite the frozen clock")
			}
			s.At = s.At.Add(100 * time.Millisecond)
		}
	})
	for _, tc := range []struct {
		name      string
		adjust    func(*progressSample, int)
		confirmMS int
	}{
		{"clock frozen", func(*progressSample, int) {}, 800},
		{"clock unavailable", func(s *progressSample, _ int) { s.ClockValid = false }, 1500},
		{"frequency unavailable", func(s *progressSample, _ int) { s.ClockFrequency = 0 }, 1500},
		{"clock moving", func(s *progressSample, _ int) { s.ClockPosition += 250000 }, 1500},
		{"clock rolls back", func(s *progressSample, ms int) {
			if ms == 500 {
				s.ClockPosition--
			}
		}, 1500},
		{"S_FALSE", func(s *progressSample, ms int) {
			if ms == 500 {
				s.ClockHR = 1
			}
		}, 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w progressWatchdog
			s := queued
			for ms := 0; ms <= tc.confirmMS; ms += 25 {
				s.At = queued.At.Add(time.Duration(ms) * time.Millisecond)
				tc.adjust(&s, ms)
				reason := ReasonNone
				if ms == tc.confirmMS {
					reason = ReasonNoProgress
				}
				check(t, &w, s, reason)
				if w.suspect() != (ms >= 350) || (w.suspect() && w.interval() != 25*time.Millisecond) {
					t.Fatalf("at %d ms suspect=%v, interval=%v", ms, w.suspect(), w.interval())
				}
			}
		})
	}
	t.Run("three consecutive healthy samples", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		check(t, &w, s, ReasonNone)
		s.At = s.At.Add(400 * time.Millisecond)
		check(t, &w, s, ReasonNone)
		for i, delta := range []uint64{1200, 1200, 0, 1200, 1200, 1200} {
			s.At = s.At.Add(25 * time.Millisecond)
			s.Submitted += delta
			check(t, &w, s, ReasonNone)
			if w.suspect() != (i < 5) {
				t.Fatalf("unexpected suspect=%v on sample %d", w.suspect(), i+1)
			}
		}
	})
	t.Run("three independent anomalies", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		for _, ms := range []int{0, 400, 800, 800} {
			s.At = queued.At.Add(time.Duration(ms) * time.Millisecond)
			check(t, &w, s, ReasonNone)
		}
		s.At = s.At.Add(25 * time.Millisecond)
		check(t, &w, s, ReasonNoProgress)
	})
	t.Run("very slow and threshold", func(t *testing.T) {
		for _, frames := range []uint64{1, 479, 480} {
			var w progressWatchdog
			s := queued
			for i := 0; i <= 15; i++ {
				want := ReasonNone
				if i == 15 && frames < 480 {
					want = ReasonNoProgress
				}
				check(t, &w, s, want)
				s.At = s.At.Add(100 * time.Millisecond)
				s.Submitted += frames
			}
		}
	})
	t.Run("idle silence and drain", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		for i := range 50 {
			s.WantPlayback = i >= 20
			if s.WantPlayback && s.Padding > 0 {
				s.Padding -= 960
			}
			check(t, &w, s, ReasonNone)
			if w.suspect() {
				t.Fatal("normal drain or silence triggered suspicion")
			}
			s.At = s.At.Add(100 * time.Millisecond)
		}
	})
	t.Run("suspend and client boundaries", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		for i := range 20 {
			s.At = s.At.Add(400 * time.Millisecond)
			switch i % 6 {
			case 0:
				s.Generation++
			case 2:
				s.AttemptID++
			case 4:
				s.At = s.At.Add(101 * time.Millisecond)
			}
			check(t, &w, s, ReasonNone)
			if w.resumeGap != (i%6 == 4) || w.suspect() != (i%2 == 1) {
				t.Fatalf("sample %d retained an old baseline", i)
			}
		}
	})
	t.Run("invalid samples retain original deadline", func(t *testing.T) {
		for _, invalidate := range []func(*progressSample){
			func(s *progressSample) { s.PaddingValid = false },
			func(s *progressSample) { s.Padding = s.Capacity + 1 },
			func(s *progressSample) { s.Submitted = uint64(s.Padding - 1) },
			func(s *progressSample) { s.Submitted--; s.Padding-- },
			func(s *progressSample) { s.Padding++ },
		} {
			var w progressWatchdog
			s := queued
			s.Padding /= 2
			check(t, &w, s, ReasonNone)
			invalidate(&s)
			for _, ms := range []int{100, 200, 300, 449, 450} {
				s.At = queued.At.Add(time.Duration(ms) * time.Millisecond)
				want := ReasonNone
				if ms == 450 {
					want = ReasonInvalidPadding
				}
				check(t, &w, s, want)
				if !w.invalidPadding() {
					t.Fatal("bad padding must pause writes")
				}
			}
		}
	})
	t.Run("rejected write with room", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		s.Padding, s.PendingFrames, s.WriteRejected = 0, 960, true
		for i := 0; i <= 8; i++ {
			want := ReasonNone
			if i == 8 {
				want = ReasonWriteBlocked
			}
			check(t, &w, s, want)
			s.At = s.At.Add(100 * time.Millisecond)
			s.ClockPosition += 1_000_000
		}
	})
	t.Run("no room is not rejection", func(t *testing.T) {
		var w progressWatchdog
		s := queued
		s.WriteNoRoom, s.PendingFrames = true, 128
		for i := 0; i <= 8; i++ {
			want := ReasonNone
			if i == 8 {
				want = ReasonNoProgress
			}
			check(t, &w, s, want)
			s.At = s.At.Add(100 * time.Millisecond)
		}
	})
	newPump := func(t *testing.T, out *mockOutput) *renderSession {
		s := &RenderSink{fence: 1}
		a := &PlaybackAuthorization{
			Revision: 1, RouteSeq: 1, MediaAllowed: true, SessionAllowed: true,
			PreferenceVerified: true, Volume: 100,
		}
		s.intent.Store(&RouteIntent{Seq: 1})
		s.auth.Store(a)
		out.control, out.started = &mockControl{}, true
		out.control.publish(1, false)
		p := &renderSession{
			sink: s, ctx: t.Context(), state: RouteSnapshot{Phase: RoutePlaying, ActiveID: "test", Generation: 1},
			device:     out.device("test", 48000, 2, 1920),
			legacyPull: func(dst []float32) bool { dst[0] = 1; return true },
		}
		p.resetPCM()
		return p
	}
	t.Run("stale tails do not restart the write deadline", func(t *testing.T) {
		p := newPump(t, &mockOutput{writeErr: errWriteRejected})
		s, a := p.sink, p.sink.auth.Load()
		start := time.Now()
		for ms := 0; ms <= 1000; ms += 5 {
			// Advance the tail's age independently of the synthetic polling clock.
			if ms > 0 && ms%155 == 0 {
				p.pcm.identity.PulledAt = start.Add(-time.Second)
			}
			reason, err := p.pump(a, start.Add(time.Duration(ms)*time.Millisecond))
			if err != nil || (reason != ReasonNone && reason != ReasonWriteBlocked) {
				t.Fatalf("at %d ms: reason %d, err %v", ms, reason, err)
			}
			if reason == ReasonWriteBlocked {
				if ms < 800 || s.Stats().FramesPulled < 5 {
					t.Fatalf("premature recovery or stale frame reused at %d ms: %+v", ms, s.Stats())
				}
				return
			}
		}
		t.Fatal("discarding stale pending PCM hid a sustained write rejection")
	})
	t.Run("high water after partial write", func(t *testing.T) {
		out := &mockOutput{queued: 1400, submitted: 1400}
		p := newPump(t, out)
		start := time.Now()
		for ms := 0; ms <= 1800; ms += 5 {
			switch ms {
			case 5:
				// The first write accepted only 520 of 960 frames.
				if out.submitted != 1920 {
					t.Fatalf("submitted %d", out.submitted)
				}
				out.queued = 1920
			case 155:
				// A small gap opens after the tail expires. Padding then
				// freezes above the threshold for pulling a new frame.
				p.pcm.identity.PulledAt = start.Add(-time.Second)
				out.queued = 1800
			}
			reason, err := p.pump(p.sink.auth.Load(), start.Add(time.Duration(ms)*time.Millisecond))
			if err != nil || (reason != ReasonNone && reason != ReasonNoProgress) {
				t.Fatalf("at %d ms: reason %d, err %v", ms, reason, err)
			}
			if reason == ReasonNoProgress {
				if ms < 1500 || out.submitted != 1920 {
					t.Fatalf("stall at %d ms, submitted %d", ms, out.submitted)
				}
				return
			}
		}
		t.Fatal("discarding the tail lost demand while real PCM was still queued")
	})
	t.Run("demand resumes behind frozen silence", func(t *testing.T) {
		out := &mockOutput{queued: 1920, submitted: 1920}
		p := newPump(t, out)
		start := time.Now()
		for ms := 0; ms <= 2000; ms += 5 {
			reason, err := p.pump(p.sink.auth.Load(), start.Add(time.Duration(ms)*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			if reason == ReasonNoProgress && ms >= 1650 && p.sink.Stats().FramesPulled == 1 {
				return
			}
			if reason != ReasonNone {
				t.Fatalf("unexpected reason %d at %d ms", reason, ms)
			}
		}
		t.Fatal("a full silent queue prevented detection of resumed demand")
	})
	t.Run("invalidated clock", func(t *testing.T) {
		for hr, reason := range map[uint32]RouteReason{0x88890004: ReasonDeviceInvalidated, 0x88890010: ReasonServiceUnavailable, 0x88890026: ReasonResourcesInvalidated} {
			var w progressWatchdog
			s := queued
			s.ClockValid, s.ClockHR = false, hr
			check(t, &w, s, reason)
		}
	})
}
