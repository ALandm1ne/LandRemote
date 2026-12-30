package netadapt

import (
	"math"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

// A run with a known first receiver timestamp, suitable for splitting a
// continuous trace across reports and wrapping both wire counters.
func twccRun(seq uint16, n int, firstUS, spacingUS int64) *rtcp.TransportLayerCC {
	const small = rtcp.TypeTCCPacketReceivedSmallDelta
	p := &rtcp.TransportLayerCC{
		BaseSequenceNumber: seq, PacketStatusCount: uint16(n), ReferenceTime: uint32(firstUS/64_000) & 0xffffff,
		PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{RunLength: uint16(n), PacketStatusSymbol: small}},
	}
	for i := range n {
		delta := spacingUS
		if i == 0 {
			delta = firstUS % 64_000
		}
		p.RecvDeltas = append(p.RecvDeltas, &rtcp.RecvDelta{Type: small, Delta: delta})
	}
	return p
}

func TestTWCCTrendAndWrap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		spacing int64
		want    DelayState
	}{
		{"stable", 10_000, DelayNormal},
		{"queue", 10_500, DelayOveruse},
		{"drain", 9_000, DelayUnderuse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e twccEstimator
			start := time.Unix(100, 0)
			seq := uint16(65530)
			for batch := range 4 {
				first := int64(0xffffff)*64_000 + int64(5*batch)*tc.spacing
				p := twccRun(seq, 5, first, tc.spacing)
				p.FbPktCount = uint8(255 + batch)
				for i := range 5 {
					e.sent(seq, 1000, start.Add(time.Duration(5*batch+i)*10*time.Millisecond))
					seq++
				}
				now := start.Add(time.Duration(5*batch+8) * 10 * time.Millisecond)
				s, ok := e.feedback(now, p)
				if !ok || !s.received || s.packets != 5*(batch+1) || s.lossMilli != 0 {
					t.Fatalf("batch %d: %+v, valid=%t", batch, s, ok)
				}
				if _, ok = e.feedback(now, p); ok {
					t.Fatal("duplicate feedback accepted")
				}
				if batch == 1 && s.delay != DelayNormal {
					t.Fatalf("premature reaction: %+v", s)
				}
				if batch == 3 {
					wantSlope := float64(tc.spacing-10_000) / 10
					if s.delay != tc.want || math.Abs(s.trend-wantSlope) > 0.001 ||
						s.sentBps != 800_000 || s.ackedBps != uint32(8_000_000_000/tc.spacing) {
						t.Fatalf("unexpected estimate: %+v", s)
					}
				}
			}
		})
	}
}

func TestTWCCBurstJitterAndIdle(t *testing.T) {
	var e twccEstimator
	start := time.Unix(100, 0)
	for i := range 90 {
		// Three packets per burst, with one 40ms OS stall in the middle.
		at := start.Add(time.Duration(i/3)*10*time.Millisecond + time.Duration(i%3)*time.Millisecond)
		e.sent(uint16(i), 1200, at)
		arrival := at.Sub(start).Microseconds()
		if i == 45 {
			arrival += 40_000
		}
		s, ok := e.feedback(at.Add(50*time.Millisecond), twccRun(uint16(i), 1, arrival, 0))
		if !ok || s.delay != DelayNormal {
			t.Fatalf("packet %d: %+v, valid=%t", i, s, ok)
		}
	}
	at := start.Add(3 * time.Second)
	e.sent(90, 100, at)
	s, ok := e.feedback(at, twccRun(90, 1, 3_000_000, 0))
	if !ok || s.packets != 1 || s.ackedBps != 0 || s.sentBps != 0 || s.trend != 0 || s.delay != DelayNormal {
		t.Fatalf("idle window retained old samples: %+v", s)
	}
}

func TestTWCCAtFPSFloor(t *testing.T) {
	var e twccEstimator
	start := time.Unix(100, 0)
	var s twccSample
	for i := range 8 {
		at := start.Add(time.Duration(i) * time.Second / 15)
		e.sent(uint16(i), 1000, at)
		s, _ = e.feedback(at.Add(100*time.Millisecond), twccRun(uint16(i), 1, int64(i)*72_000, 0))
	}
	if s.delay != DelayOveruse {
		t.Fatalf("queue growth undetected at 15 fps: %+v", s)
	}
}

func TestTWCCVectorsLateAndMissing(t *testing.T) {
	var e twccEstimator
	start := time.Unix(100, 0)
	for i := range 7 {
		if i != 2 { // another stream in the shared TWCC sequence space
			e.sent(uint16(i), 1000, start.Add(time.Duration(i)*10*time.Millisecond))
		}
	}
	p := &rtcp.TransportLayerCC{
		PacketStatusCount: 7,
		PacketChunks: []rtcp.PacketStatusChunk{
			&rtcp.RunLengthChunk{RunLength: 1, PacketStatusSymbol: 1},
			&rtcp.StatusVectorChunk{SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit, SymbolList: []uint16{0, 1, 2, 3, 1, 1, 0}},
		},
		RecvDeltas: []*rtcp.RecvDelta{
			{Type: 1}, {Type: 1, Delta: 35_000}, {Type: 2, Delta: -5_000},
			{Type: 1, Delta: 20_000}, {Type: 1, Delta: 10_000},
		},
	}
	now := start.Add(100 * time.Millisecond)
	s, ok := e.feedback(now, p)
	if !ok || !s.received || s.packets != 6 || s.lossMilli != 166 || s.ackedBps != 400_000 {
		t.Fatalf("mixed statuses: %+v", s)
	}
	// A late ACK replaces the missing status. The overlapped remainder
	// cannot contribute additional bytes, losses or trend points.
	late := twccRun(0, 7, 0, 10_000)
	late.PacketChunks = []rtcp.PacketStatusChunk{&rtcp.StatusVectorChunk{
		SymbolSize: rtcp.TypeTCCSymbolSizeOneBit, SymbolList: []uint16{1, 1, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0, 0, 0},
	}}
	s, ok = e.feedback(now, late)
	if !ok || s.packets != 6 || s.lossMilli != 0 || s.ackedBps != 533_333 || e.delay.groups != 4 {
		t.Fatalf("late correction: %+v, groups=%d", s, e.delay.groups)
	}
	if _, ok = e.feedback(now, p); ok {
		t.Fatal("old report resurrected a corrected loss")
	}
}

func TestTWCCRejectsMalformedAndStale(t *testing.T) {
	var e twccEstimator
	now := time.Unix(100, 0)
	e.sent(0, 1200, now)
	for i, mutate := range []func(*rtcp.TransportLayerCC){
		func(p *rtcp.TransportLayerCC) { p.PacketStatusCount = 0 },
		func(p *rtcp.TransportLayerCC) { p.PacketStatusCount = 65535 },
		func(p *rtcp.TransportLayerCC) { p.ReferenceTime = 1 << 24 },
		func(p *rtcp.TransportLayerCC) { p.PacketChunks[0] = nil },
		func(p *rtcp.TransportLayerCC) { p.PacketChunks[0] = (*rtcp.RunLengthChunk)(nil) },
		func(p *rtcp.TransportLayerCC) { p.PacketChunks[0] = (*rtcp.StatusVectorChunk)(nil) },
		func(p *rtcp.TransportLayerCC) { p.PacketChunks[0] = &rtcp.RunLengthChunk{RunLength: 3} },
		func(p *rtcp.TransportLayerCC) { p.PacketChunks[0] = &rtcp.RunLengthChunk{} },
		func(p *rtcp.TransportLayerCC) {
			p.PacketChunks[0] = &rtcp.StatusVectorChunk{SymbolList: []uint16{1, 4}}
		},
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas[1] = nil },
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas = p.RecvDeltas[:1] },
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas = append(p.RecvDeltas, &rtcp.RecvDelta{}) },
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas[1].Delta = math.MaxInt64 },
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas[1].Delta = -250 },
		func(p *rtcp.TransportLayerCC) { p.RecvDeltas[1].Type = rtcp.TypeTCCPacketReceivedLargeDelta },
	} {
		p := twccRun(0, 2, 0, 1000)
		mutate(p)
		if _, ok := e.feedback(now, p); ok || e.history[0].reported {
			t.Fatalf("case %d: accepted part of a malformed report", i)
		}
	}
	p := twccRun(0, 1, 0, 0)
	if _, ok := e.feedback(now.Add(10*time.Second), p); ok {
		t.Fatal("accepted expired send")
	}
	e.sent(twccHistorySize, 1200, now)
	if _, ok := e.feedback(now, p); ok {
		t.Fatal("aliased an overwritten sequence number")
	}
}

func TestTWCCNoPerPacketAllocation(t *testing.T) {
	var e twccEstimator
	p := twccRun(0, 1, 0, 0)
	now := time.Unix(100, 0)
	if n := testing.AllocsPerRun(1000, func() {
		e.sent(p.BaseSequenceNumber, 1200, now)
		e.feedback(now, p)
		p.BaseSequenceNumber++
	}); n != 0 {
		t.Fatalf("%v allocations per send and ACK", n)
	}
}
