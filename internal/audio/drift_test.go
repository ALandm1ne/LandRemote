package audio

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

func TestBalancedInventory(t *testing.T) {
	for _, prefetched := range []int{0, 480, 960} {
		var d DriftController
		for i := range 80 {
			o := PlayoutObservation{Cycle: uint64(i), Contiguous: 2880 - prefetched, Prefetched: prefetched, Target: 2880, Normal: true}
			if d.Step(o) != 0 || d.smooth != 0 {
				t.Fatalf("balanced observation %+v produced %+v", o, d)
			}
		}
	}
	j := NewJitterBuffer(JitterConfig{})
	for i := range 3 {
		j.Push(Packet{Seq: uint16(i), Payload: []byte{1}})
	}
	if _, a := j.PopForRender(); a != PopDecode {
		t.Fatal(a)
	}
	if got := j.ledger.pull; got.Contiguous != 2880 || got.Prefetched != 0 {
		t.Fatal(got)
	}
	j.AdvancePlayout(480)
	if got := j.inventoryLocked(); got.Contiguous != 1920 || got.Prefetched != 480 || j.drift.started {
		t.Fatal(got, j.drift)
	}
	j.AdvancePlayout(480)
	if j.drift.smooth != 0 || j.drift.ppm != 0 || j.drift.cycle != 1 {
		t.Fatal(j.drift)
	}
}

func TestInventoryStopsAtHole(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	for _, seq := range []uint16{65534, 65535, 1, 2, 3, 4, 5, 6, 7, 8} {
		j.Push(Packet{Seq: seq, Payload: []byte{1}})
	}
	j.Pop()
	j.PopForRender()
	if o := j.ledger.pull; o.Contiguous != FrameSamples || o.Prefetched != 0 || o.Target != 2880 {
		t.Fatal(o)
	}
	j.AdvancePlayout(864)
	if _, a := j.PopForRender(); a != PopPLC {
		t.Fatal(a)
	}
	if o := j.inventoryLocked(); o.Contiguous != 0 || o.Prefetched != 96 {
		t.Fatalf("included PLC, history or isolated packets: %+v", o)
	}
	j.AdvancePlayout(96)
	if j.drift.smooth >= 0 || j.drift.ppm > 0 {
		t.Fatal(j.drift)
	}
	before := j.drift.smooth
	j.AdvancePlayout(FrameSamples)
	if j.drift.smooth != before {
		t.Fatal("PLC changed the filtered error")
	}
	j.Reset()
	for _, seq := range []uint16{65535, 0, 1} {
		j.Push(Packet{Seq: seq, Payload: []byte{1}})
	}
	j.PopForRender()
	if j.ledger.pull.Contiguous != 2880 {
		t.Fatal("inventory stopped at wrap")
	}
}

func TestDriftArrivalDuringDecode(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	for seq := range uint16(3) {
		pushSeq(j, seq)
	}
	j.PopForRender()
	j.AdvancePlayout(864)
	pushSeq(j, 3)
	j.PopForRender()
	if got := j.ledger.pull; got.Contiguous != 2880 || got.Prefetched != 96 {
		t.Fatal(got)
	}
	pushSeq(j, 4) // arrived after the second pop
	j.AdvancePlayout(FrameSamples)
	j.AdvancePlayout(96)
	if j.drift.cycle != 2 || j.drift.smooth != 0 || j.drift.ppm != 0 {
		t.Fatalf("late arrival leaked into an earlier observation: %+v", j.drift)
	}
}

func TestDriftSlopeAndReset(t *testing.T) {
	for _, sign := range []int{-1, 1} {
		var d DriftController
		o := PlayoutObservation{Normal: true, Contiguous: 5760 + sign*3960, Target: 5760}
		if got := d.Step(o); got != sign*39 {
			t.Fatalf("first update %d, want %d", got, sign*39)
		}
		o.Contiguous = 5760 + sign*5760
		for i := 1; i <= 100; i++ {
			o.Cycle++
			if got := d.Step(o); got != sign*min(5000, 39+100*i) {
				t.Fatalf("cycle %d, got %+v", i, d)
			}
			previous := d
			d.Step(o)
			d.Step(PlayoutObservation{Cycle: o.Cycle + 1, Contiguous: math.MaxInt, Target: 1, Normal: true})
			if d != previous {
				t.Fatal("duplicate or invalid observation applied", d)
			}
		}
		frozen := d.smooth
		o.Normal = false
		for i := 1; i <= 55; i++ {
			o.Cycle++
			if got := d.Step(o); got != sign*max(0, 5000-100*i) || d.smooth != frozen {
				t.Fatalf("abnormal cycle %d, got %+v", i, d)
			}
		}
		o.Generation++
		o.Cycle, o.Normal, o.Contiguous = 0, true, o.Target
		if d.Step(o) != 0 || d.smooth != 0 {
			t.Fatal("generation retained drift", d)
		}
		o.Epoch++
		o.Contiguous += 5760 * sign
		if d.Step(o) != 100*sign {
			t.Fatal("epoch did not accept first cycle", d)
		}
		d.Reset()
		if d != (DriftController{}) {
			t.Fatal(d)
		}
	}
}

func TestDriftPrefetchConservation(t *testing.T) {
	rng := rand.New(rand.NewSource(1234))
	direct, fir := NewJitterBuffer(JitterConfig{}), NewJitterBuffer(JitterConfig{})
	seq := uint16(65500)
	for cycle := 1; cycle <= 2000; cycle++ {
		// Vary arrival depth and prefetch independently. Both consumers
		// see the same network trace before allocating the next 960 frames.
		n := 1
		switch cycle % 80 {
		case 1:
			n = 3
		case 40, 41:
			n = 0
		}
		if cycle == 1 {
			n += 3
		}
		for range n {
			p := Packet{Seq: seq, Payload: []byte{1}}
			seq++
			direct.Push(p)
			fir.Push(p)
		}
		want := direct.inventoryLocked()
		got := fir.inventoryLocked()
		if want.Contiguous != got.Prefetched+got.Contiguous {
			t.Fatalf("cycle %d inventory %+v vs %+v", cycle, want, got)
		}
		if _, action := direct.Pop(); action != PopDecode {
			t.Fatal(action)
		}
		for depth := 1 + rng.Intn(3); fir.ledger.count < depth; {
			if _, action := fir.PopForRender(); action != PopDecode {
				t.Fatal(action)
			}
			fir.FinishDecode(true)
		}
		for left := FrameSamples; left > 0; {
			if fir.drift.cycle != uint64(cycle-1) {
				t.Fatal("early update", cycle, fir.drift)
			}
			chunk := min(left, 1+rng.Intn(193))
			fir.AdvancePlayout(chunk)
			left -= chunk
		}
		if direct.drift != fir.drift || fir.drift.cycle != uint64(cycle) {
			t.Fatalf("cycle %d, direct %+v vs FIR %+v", cycle, direct.drift, fir.drift)
		}
	}
}

// A 20 ms source block lasts 1/(1+ppm/1e6) nominal packet periods at
// the device. Advance an independent sender clock in Q40 packet periods.
// The worst-case total truncation over 26 h is under .005 source frames.
func TestDriftClockSoak(t *testing.T) {
	const cycles = int(26 * time.Hour / FrameDuration)
	const one int64 = 1 << 40
	for _, clock := range []int{-1000, -500, -300, -100, -50, 0, 50, 100, 300, 500, 1000} {
		var d DriftController
		phase := one / 2
		queue, low, high, peak := 3, 3, 3, 0
		var sent, ppmSum int64
		var timestamp uint32
		var wrapped bool
		for i := range cycles {
			if queue <= 0 || queue >= 12 {
				t.Fatalf("%+d ppm, cycle %d, PLC or overflow at queue=%d", clock, i, queue)
			}
			ppm := d.Step(PlayoutObservation{Cycle: uint64(i), Contiguous: queue * FrameSamples, Target: 3 * FrameSamples, Normal: true})
			peak = max(peak, ppm, -ppm)
			ppmSum += int64(ppm)
			phase += one * int64(1_000_000+clock) / int64(1_000_000+ppm)
			arrivals := phase / one
			phase %= one
			sent += arrivals
			previous := timestamp
			timestamp += uint32(arrivals * FrameSamples)
			wrapped = wrapped || timestamp < previous
			queue += int(arrivals) - 1
			low, high = min(low, queue), max(high, queue)
		}
		avg := float64(ppmSum) / float64(cycles)
		t.Logf("%+d ppm, 26 h queue %d..%d, peak %d ppm, mean %.4f ppm", clock, low, high, peak, avg)
		if low < 2 || high > 4 || !wrapped || sent-int64(cycles) != int64(queue-3) || timestamp != uint32(sent*FrameSamples) ||
			math.Abs(avg-float64(clock)) > 2 || (clock == 0 && peak != 0) {
			t.Fatalf("clock %d ppm did not converge without packet loss", clock)
		}
	}
}
