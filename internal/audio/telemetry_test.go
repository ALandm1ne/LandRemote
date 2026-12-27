package audio

import (
	"math"
	"sync"
	"testing"
)

func TestTelemetryUnderrunAndRebuffer(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 2, MaxFrames: 8, MaxConsecutivePLC: 2})
	initial := TelemetrySnapshot{MinMs: 40, TargetMs: 40, MaxMs: 100}
	pop(t, j, PopSilence)
	if got := j.Telemetry(); got != initial {
		t.Fatal(got)
	}
	pushSeq(j, 65535)
	pushSeq(j, 0)
	if got := j.Telemetry().BufferedMs; got != 40 {
		t.Fatal(got)
	}
	pop(t, j, PopDecode)
	pop(t, j, PopDecode)
	pop(t, j, PopPLC)
	pop(t, j, PopPLC)
	if s := j.Telemetry(); s.PLCFrames != 2 || s.UnderrunCount != 1 || s.TargetMs != 60 || s.Rebuffers != 0 {
		t.Fatal(s)
	}
	for range 8 {
		pop(t, j, PopSilence)
	}
	pushSeq(j, 0)
	for seq := uint16(1); seq <= 3; seq++ {
		pushSeq(j, seq)
	}
	pop(t, j, PopDecode)
	s := j.Telemetry()
	if s.LateDrops != 1 || s.UnderrunCount != 1 || s.Rebuffers != 1 || s.BufferedMs != 40 {
		t.Fatal(s)
	}
	j.Reset()
	if got := j.Telemetry(); got != initial {
		t.Fatal(got)
	}
}

func TestTelemetryLossIsNotStarvation(t *testing.T) {
	_, carrier := fecPackets(t)
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1})
	pushSeq(j, 1)
	pop(t, j, PopDecode)
	j.Push(Packet{Seq: 3, Payload: carrier})
	pop(t, j, PopFEC)
	pop(t, j, PopDecode)
	pushSeq(j, 5)
	pop(t, j, PopPLC)
	pop(t, j, PopDecode)
	if s := j.Telemetry(); s.UnderrunCount != 0 || s.PLCFrames != 1 || s.TargetMs != 20 {
		t.Fatal(s)
	}
}

func TestTelemetryOverflowCountsOnlyPackets(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1, MaxFrames: 4})
	for i := range 6 {
		pushSeq(j, uint16(i))
	}
	pushSeq(j, 5) // duplicate
	pushSeq(j, 1) // late
	if s := j.Telemetry(); s.OverflowDrops != 2 || s.LateDrops != 1 || s.BufferedMs != 80 {
		t.Fatal(s)
	}
	j.SetConfig(JitterConfig{TargetFrames: 1, MaxFrames: 2})
	pushSeq(j, 100)
	if s := j.Telemetry(); s.OverflowDrops != 6 || s.BufferedMs != 20 || s.MaxMs != 20 {
		t.Fatal(s)
	}
	if got := j.Stats().DroppedOverrun; got != 99 {
		t.Fatalf("legacy sequence advance count %d", got)
	}
}

func TestSparseQueueLiveShrink(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	pushSeq(j, 65535)
	pushSeq(j, 10)
	j.SetConfig(JitterConfig{TargetFrames: 2, MaxFrames: 2})
	pushSeq(j, 0)
	pushSeq(j, 9)
	if s := j.Telemetry(); s.OverflowDrops != 1 || s.LateDrops != 1 || s.BufferedMs != 40 {
		t.Fatal(s)
	}
	if pop(t, j, PopDecode)[1] != 9 || pop(t, j, PopDecode)[1] != 10 {
		t.Fatal("wrong retained window")
	}
}

func TestDriftRelaxesOnStarvation(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	for seq := range uint16(12) {
		pushSeq(j, seq)
	}
	for range 12 {
		pop(t, j, PopDecode)
	}
	before := j.Telemetry().DriftPPM
	if before <= 0 {
		t.Fatalf("buffer did not build positive drift: %d", before)
	}
	pop(t, j, PopPLC)
	pushSeq(j, 12)
	pop(t, j, PopDecode)
	if after := j.Telemetry().DriftPPM; after != before-200 {
		t.Fatalf("stale excess queue estimate: %d -> %d", before, after)
	}
}

func TestAdaptiveBurstAndCleanDecay(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	var seq uint16
	push := func(n int) {
		for range n {
			pushSeq(j, seq)
			seq++
		}
	}
	push(3)
	for range 3 {
		pop(t, j, PopDecode)
	}
	// One missed deadline raises the target. Catch-up includes the delayed
	// packet, which must still be played. The next three missed arrivals fit.
	pop(t, j, PopPLC)
	push(4)
	for i := range 4 {
		if got := pop(t, j, PopDecode)[1]; got != byte(3+i) {
			t.Fatalf("lost delayed packet, got %d", got)
		}
	}
	push(3)
	for i := 5; i <= 250; i++ {
		push(1)
		pop(t, j, PopDecode)
		want := 80
		if i == 250 {
			want = 60
		}
		if s := j.Telemetry(); s.TargetMs != want || s.UnderrunCount != 1 || s.PLCFrames != 1 || s.Rebuffers != 0 || s.OverflowDrops != 0 {
			t.Fatalf("frame %d: %+v", i, s)
		}
	}
}

func TestDriftConvergesWithoutPacketSkips(t *testing.T) {
	// A virtual device consumes PCM at exactly 48 kHz. For each frame's
	// actual duration, enqueue the corresponding number of 20 ms packets.
	for _, extra := range []int{-1, 2} {
		j := NewJitterBuffer(JitterConfig{})
		r := NewLinearResampler(SampleRate, Channels, SampleRate, Channels)
		var seq uint16
		push := func() { pushSeq(j, seq); seq++ }
		for range 3 {
			push()
		}
		pop(t, j, PopDecode)
		for range 1 + extra {
			push()
		}
		var frame [FrameFloats]float32
		var pcm []float32
		elapsed, prevRate := FrameSamples/2, 0
		var last float32
		for i := range 1000 {
			pop(t, j, PopDecode)
			s := j.Telemetry()
			if d := s.DriftPPM - prevRate; d < -100 || d > 100 || s.DriftPPM < -5000 || s.DriftPPM > 5000 {
				t.Fatalf("unsafe slew %d -> %d", prevRate, s.DriftPPM)
			}
			if i == 100 && s.DriftPPM*extra <= 0 {
				t.Fatalf("correction in wrong direction: %+v", s)
			}
			prevRate = s.DriftPPM
			r.SetDriftPPM(prevRate)
			// An integer number of cycles per frame makes frame boundaries
			// as smooth as the rest of the waveform.
			if i == 0 {
				for k := range FrameSamples {
					frame[2*k] = tone(250, k)
					frame[2*k+1] = -frame[2*k]
				}
			}
			pcm = r.Process(frame[:], pcm)
			for k := 0; k < len(pcm); k += Channels {
				if math.Abs(float64(pcm[k]-last)) > .014 || pcm[k+1] != -pcm[k] {
					t.Fatalf("discontinuity at frame %d sample %d", i, k/Channels)
				}
				last = pcm[k]
			}
			elapsed += len(pcm) / Channels
			for elapsed >= FrameSamples {
				push()
				elapsed -= FrameSamples
			}
		}
		if s := j.Telemetry(); s.DriftPPM != 0 || s.BufferedMs != s.TargetMs || s.OverflowDrops != 0 || s.PLCFrames != 0 {
			t.Fatalf("extra %d: %+v", extra, s)
		}
	}
}

func TestTelemetryConcurrentPublication(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 2000 {
			pushSeq(j, uint16(i))
		}
	})
	wg.Go(func() {
		for i := range 2000 {
			j.Pop()
			if i%100 == 0 {
				j.Reset()
				j.SetConfig(JitterConfig{TargetFrames: i%7 + 1})
			}
		}
	})
	for range 5000 {
		s := j.Telemetry()
		if s.TargetMs < s.MinMs || s.TargetMs > s.MaxMs || s.BufferedMs > 240 || s.BufferedMs%20 != 0 {
			t.Errorf("inconsistent snapshot: %+v", s)
			break
		}
	}
	wg.Wait()
}

func TestTelemetryNoPublicationAllocations(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1})
	p := Packet{Payload: []byte{1}}
	j.Push(p)
	before := j.Telemetry()
	// Duplicate packets don't need to clone a new payload. They exercise
	// both sides of telemetry publication without measuring payload ownership.
	if allocs := testing.AllocsPerRun(1000, func() {
		j.Push(p)
		_ = j.Telemetry()
	}); allocs != 0 {
		t.Fatalf("telemetry publication allocated %.2f times per packet", allocs)
	}
	j.Reset()
	if before.BufferedMs != 20 || j.Telemetry().BufferedMs != 0 {
		t.Fatalf("snapshot changed across reset: %+v", before)
	}
}
