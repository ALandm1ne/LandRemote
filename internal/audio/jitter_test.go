package audio

import (
	"bytes"
	"testing"
)

func pushSeq(j *JitterBuffer, seq uint16) { j.Push(Packet{Seq: seq, Payload: []byte{0xf8, byte(seq)}}) }

func TestReprimeSequenceFloor(t *testing.T) {
	cfg := JitterConfig{TargetFrames: 2, MaxFrames: 8, MaxConsecutivePLC: 3}
	j := NewJitterBuffer(cfg)
	if got := j.Reprime(); got != (ReprimeResult{}) {
		t.Fatal("new epoch acquired a spurious floor", got)
	}
	for _, seq := range []uint16{65535, 65534, 0, 1} {
		pushSeq(j, seq)
	}
	want := ReprimeResult{Discarded: 4, MinSeq: 2, HasMinSeq: true}
	if got := j.Reprime(); got != want {
		t.Fatalf("wrap: %+v, want %+v", got, want)
	}
	want.Discarded = 0
	if got := j.Reprime(); got != want {
		t.Fatalf("empty Reprime moved floor: %+v", got)
	}
	pushSeq(j, 65535)
	pushSeq(j, 1)
	pop(t, j, PopSilence)
	if s := j.Stats(); s.DroppedLate != 2 || s.PacketsReceived != 6 {
		t.Fatal(s)
	}
	pushSeq(j, 2)
	pop(t, j, PopSilence)
	pushSeq(j, 3)
	pop(t, j, PopDecode)
	pop(t, j, PopDecode)
	pop(t, j, PopPLC)
	before, tele := j.Stats(), j.Telemetry()
	if got := j.Reprime(); got != (ReprimeResult{MinSeq: 4, HasMinSeq: true}) {
		t.Fatal("empty after playout and concealment", got)
	}
	if j.cfg != cfg || j.Stats() != before || j.active || j.underrunPLC != 0 || j.consecutivePLC != 0 ||
		j.cleanFrames != 0 || j.drift != (DriftController{}) || j.ledger != (playoutLedger{}) || j.primeWaits != 0 {
		t.Fatalf("config, history or counters incorrect after Reprime: %+v", j.Snapshot())
	}
	tele.BufferedMs, tele.TargetMs, tele.DriftPPM = 0, tele.MinMs, 0
	if got := j.Telemetry(); got != tele {
		t.Fatalf("telemetry %+v, want %+v", got, tele)
	}
	pushSeq(j, 3)
	pushSeq(j, 4)
	pushSeq(j, 10)
	if got := j.Reprime(); got != (ReprimeResult{Discarded: 2, MinSeq: 11, HasMinSeq: true}) {
		t.Fatal("sparse tail", got)
	}
	pushSeq(j, 8)
	if j.Stats().DroppedLate != 4 || j.Snapshot().QueuedFrames != 0 {
		t.Fatal("stale gap survived", j.Snapshot())
	}
	j.Reset()
	pushSeq(j, 0)
	if got := j.Reprime(); got != (ReprimeResult{Discarded: 1, MinSeq: 1, HasMinSeq: true}) {
		t.Fatal("new media epoch retained old floor", got)
	}
}

func pop(t *testing.T, j *JitterBuffer, want PopAction) []byte {
	t.Helper()
	p, a := j.Pop()
	if a != want {
		t.Fatalf("action %v, want %v; stats %+v", a, want, j.Stats())
	}
	if (want == PopSilence || want == PopPLC) && p != nil {
		t.Fatal("unexpected payload")
	}
	return p
}

func TestJitterPrimeReorderWrap(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 2})
	pop(t, j, PopSilence)
	pushSeq(j, 0)
	pop(t, j, PopSilence)
	pushSeq(j, 65535)
	pushSeq(j, 0)
	for _, seq := range []uint16{65535, 0} {
		if p := pop(t, j, PopDecode); p[1] != byte(seq) {
			t.Fatalf("unexpected payload %x", p)
		}
	}
	pushSeq(j, 65535)
	pushSeq(j, 2)
	pushSeq(j, 1)
	for _, seq := range []uint16{1, 2} {
		if pop(t, j, PopDecode)[1] != byte(seq) {
			t.Fatal("playout order")
		}
	}
	want := JitterStats{PacketsReceived: 6, PacketsPlayed: 4, SilenceFrames: 2, DroppedDuplicate: 1, DroppedLate: 1}
	if got := j.Stats(); got != want {
		t.Fatalf("stats %+v want %+v", got, want)
	}
}

func TestJitterSinglePacketLossAndReprime(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 2, MaxConsecutivePLC: 5})
	pushSeq(j, 10)
	pop(t, j, PopSilence)
	pop(t, j, PopDecode)
	pushSeq(j, 12)
	pop(t, j, PopPLC)
	pop(t, j, PopDecode)
	for range 5 {
		pop(t, j, PopPLC)
	}
	for range 3 {
		pop(t, j, PopSilence)
	}
	pushSeq(j, 12) // a delayed duplicate must not start a fresh talkspurt
	pop(t, j, PopSilence)
	if j.Stats().DroppedLate != 1 {
		t.Fatal(j.Stats())
	}
	pushSeq(j, 100)
	pop(t, j, PopSilence) // the underrun raised the target to three
	pop(t, j, PopSilence)
	pop(t, j, PopDecode)
	if j.Stats().PLCFrames != 6 {
		t.Fatal(j.Stats())
	}
	j.Reset()
	if j.Stats() != (JitterStats{}) {
		t.Fatal("stale stats")
	}
	pop(t, j, PopSilence)
}

func TestJitterFECAndPayloadOwnership(t *testing.T) {
	_, carrier := fecPackets(t)
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1})
	pushSeq(j, 65534)
	pop(t, j, PopDecode)
	network := bytes.Clone(carrier)
	j.Push(Packet{Seq: 0, Payload: network})
	clear(network)
	if p := pop(t, j, PopFEC); !bytes.Equal(p, carrier) {
		t.Fatal("aliased FEC carrier")
	}
	if p := pop(t, j, PopDecode); !bytes.Equal(p, carrier) {
		t.Fatal("lost carrier primary")
	}
	if s := j.Stats(); s.FECFrames != 1 || s.PLCFrames != 0 || s.PacketsPlayed != 2 {
		t.Fatal(s)
	}
}

func TestJitterOverrunAndBufferedRestart(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 2, MaxFrames: 4, MaxConsecutivePLC: 1})
	for i := range 7 {
		pushSeq(j, uint16(65532+i))
	}
	if s := j.Stats(); s.DroppedOverrun != 3 {
		t.Fatal(s)
	}
	for _, seq := range []uint16{65535, 0, 1, 2} {
		if pop(t, j, PopDecode)[1] != byte(seq) {
			t.Fatal("overrun window")
		}
	}
	pushSeq(j, 100)
	if s := j.Stats(); s.DroppedOverrun != 97 {
		t.Fatal(s)
	}
	pop(t, j, PopPLC)
	pop(t, j, PopSilence)
	pop(t, j, PopSilence)
	if pop(t, j, PopDecode)[1] != 100 {
		t.Fatal("lost pending packet when re-priming")
	}
}

func TestJitterBufferDTXSilenceResume(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 2, MaxFrames: 6, MaxConsecutivePLC: 3})
	pushSeq(j, 10)
	pushSeq(j, 11)
	if pop(t, j, PopDecode)[1] != 10 || pop(t, j, PopDecode)[1] != 11 {
		t.Fatal("initial playout failed")
	}
	// Host pauses sending during desktop silence -> PLC then idle silence.
	for range 3 {
		pop(t, j, PopPLC)
	}
	pop(t, j, PopSilence)
	pop(t, j, PopSilence)

	// Stale packets from before the pause are still rejected.
	pushSeq(j, 11)
	if s := j.Stats(); s.DroppedLate != 1 {
		t.Fatalf("expected stale packet before pause dropped, got %+v", s)
	}

	// Host resumes with the next sequential RTP packet (12, 13): must not be dropped as late.
	pushSeq(j, 12)
	pop(t, j, PopSilence)
	pushSeq(j, 13)
	pop(t, j, PopSilence)
	if pop(t, j, PopDecode)[1] != 12 || pop(t, j, PopDecode)[1] != 13 {
		t.Fatal("resumed stream after DTX silence lost leading packets")
	}
	if s := j.Stats(); s.DroppedLate != 1 {
		t.Fatalf("unexpected late drops after resume: %+v", s)
	}
}

func TestJitterUnderrunDoesNotDropDelayedPacket(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1})
	pushSeq(j, 65535)
	pop(t, j, PopDecode)
	pop(t, j, PopPLC)
	pop(t, j, PopPLC)
	for seq := range uint16(3) {
		pushSeq(j, seq)
	}
	for seq := range uint16(3) {
		if got := pop(t, j, PopDecode)[1]; got != byte(seq) {
			t.Fatalf("decoded %d, want %d", got, seq)
		}
	}
	want := JitterStats{PacketsReceived: 4, PacketsPlayed: 4, PLCFrames: 2}
	if got := j.Stats(); got != want {
		t.Fatalf("stats %+v, want %+v", got, want)
	}
}

func TestJitterUnderrunFollowedByConfirmedLoss(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{TargetFrames: 1})
	pushSeq(j, 10)
	pop(t, j, PopDecode)
	pop(t, j, PopPLC)
	pushSeq(j, 12)
	if got := pop(t, j, PopDecode)[1]; got != 12 || j.Stats().PLCFrames != 1 {
		t.Fatalf("decoded %d, stats %+v", got, j.Stats())
	}
	// A larger gap after exhausting PLC must re-prime exactly at the carrier.
	for range 4 {
		pop(t, j, PopPLC)
	}
	pushSeq(j, 20)
	pop(t, j, PopSilence)
	pushSeq(j, 21)
	pushSeq(j, 22)
	if got := pop(t, j, PopDecode)[1]; got != 20 {
		t.Fatalf("decoded %d after re-priming, want 20", got)
	}
}

func TestJitterAdaptiveTargetGrowsAndDecays(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	if j.currentTarget != 3 || j.cfg.MaxFrames != 12 || j.cfg.MaxConsecutivePLC != 4 {
		t.Fatalf("unexpected defaults %+v, target %d", j.cfg, j.currentTarget)
	}
	pushSeq(j, 0)
	pop(t, j, PopSilence)
	pushSeq(j, 1)
	pop(t, j, PopSilence)
	pushSeq(j, 2)
	for range 3 {
		pop(t, j, PopDecode)
	}
	seq := uint16(3)
	play := func() {
		pushSeq(j, seq)
		seq++
		pop(t, j, PopDecode)
	}
	for _, want := range []int{4, 5, 6, 6} {
		pop(t, j, PopPLC)
		pop(t, j, PopPLC)
		if j.currentTarget != want {
			t.Fatalf("underrun target %d, want %d", j.currentTarget, want)
		}
		play()
	}
	for want := 6; want > 3; want-- {
		clean := 0
		if want == 6 {
			clean = 1 // decoded immediately after the last underrun
		}
		for range 249 - clean {
			play()
		}
		if j.currentTarget != want {
			t.Fatalf("target fell early to %d", j.currentTarget)
		}
		play()
		if j.currentTarget != want-1 || j.cleanFrames != 0 {
			t.Fatalf("after 250 clean frames: target %d, clean %d", j.currentTarget, j.cleanFrames)
		}
	}
	pop(t, j, PopPLC)
	j.Reset()
	if j.currentTarget != 3 || j.primeWaits != 0 || j.cleanFrames != 0 || j.underrunPLC != 0 {
		t.Fatal("reset retained adaptive playout state")
	}
}

func TestJitterLiveConfig(t *testing.T) {
	cfg, ok := JitterPolicyConfig("low")
	if !ok {
		t.Fatal(cfg)
	}
	j := NewJitterBuffer(cfg)
	for i := 0; i < 3; i++ {
		pushSeq(j, uint16(65530+i))
	}
	pop(t, j, PopDecode)
	for _, step := range []struct {
		mode   string
		target int
	}{{"balanced", 3}, {"smooth", 5}} {
		cfg, ok := JitterPolicyConfig(step.mode)
		if !ok {
			t.Fatal(step)
		}
		j.SetConfig(cfg)
		if j.Snapshot().CurrentTargetFrames != step.target {
			t.Fatal(j.Snapshot())
		}
		pop(t, j, PopDecode)
	}
	// A full smooth queue crosses the RTP wrap. Shrink it without re-priming.
	for i := 3; i < 19; i++ {
		pushSeq(j, uint16(65530+i))
	}
	low, _ := JitterPolicyConfig("low")
	j.SetConfig(low)
	snapshot := j.Snapshot()
	if snapshot.QueuedFrames != 8 || snapshot.CurrentTargetFrames != 5 || snapshot.DroppedOverrun != 8 {
		t.Fatal(snapshot)
	}
	for i := 11; i < 19; i++ {
		if got := pop(t, j, PopDecode)[1]; got != byte(65530+i) {
			t.Fatal(i, got)
		}
	}
	if _, ok := JitterPolicyConfig("unknown"); ok {
		t.Fatal("unknown policy")
	}
}

func TestJitterFailedDecodeAndUnavailable(t *testing.T) {
	j := NewJitterBuffer(JitterConfig{})
	for seq := range uint16(12) {
		pushSeq(j, seq)
	}
	for range 5 {
		j.PopForRender()
		j.FinishDecode(true)
		j.AdvancePlayout(FrameSamples)
	}
	before := j.drift
	if before.ppm != 500 {
		t.Fatal(before)
	}
	j.PopForRender()
	j.FinishDecode(false)
	if o := j.inventoryLocked(); o.Contiguous != 0 || o.Prefetched != 0 {
		t.Fatal("counted a failed decode", o)
	}
	j.AdvancePlayout(FrameSamples)
	j.PlayoutUnavailable()
	if j.drift.ppm != before.ppm-200 || j.drift.smooth != before.smooth {
		t.Fatal("failed decode or device absence changed the estimator", j.drift)
	}
	j.PopForRender()
	j.AdvancePlayout(200)
	j.DiscardPrefetch()
	if j.ledger != (playoutLedger{}) || j.drift.ppm != before.ppm-200 {
		t.Fatal("discarded FIR input advanced the controller")
	}
	j.PopForRender()
	j.AdvancePlayout(FrameSamples)
	if j.drift.ppm != before.ppm-300 || j.drift.smooth != before.smooth {
		t.Fatal("device switch did not freeze integration")
	}
	j.PopForRender()
	j.AdvancePlayout(200)
	j.ResetPlayout()
	j.AdvancePlayout(FrameSamples - 200)
	if j.drift != (DriftController{}) || j.ledger != (playoutLedger{}) || j.Snapshot().QueuedFrames != 3 {
		t.Fatal("stale allocation survived reset or network queue lost")
	}
}
