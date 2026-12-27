package winaudio

import (
	"errors"
	"math"
	"testing"
	"time"

	"landremote/internal/audio"
)

const testCaptureQPC uint64 = 9_001_000_000

type clockTrace struct {
	*captureClock
	t      *testing.T
	origin time.Time
	frames [][]float32
	gaps   []uint64
}

func traceCapture(t *testing.T, rate int) *clockTrace {
	t.Helper()
	r := &clockTrace{t: t, origin: time.Unix(10, 0)}
	h := CaptureHooks{
		OnSamples: func(pcm []float32, silent bool) error {
			if len(pcm) != audio.FrameFloats || silent != audio.IsExactSilence(pcm) {
				t.Fatal("invalid PCM or silence flag")
			}
			r.frames = append(r.frames, append([]float32(nil), pcm...))
			return nil
		},
		OnGap: func(n uint64) error {
			r.gaps = append(r.gaps, n)
			return nil
		},
	}
	r.captureClock = newCaptureClock(CaptureConfig{Hooks: h}, &CaptureStats{})
	if err := r.start(r.origin, rate, audio.StereoFLFR); err != nil {
		t.Fatal(err)
	}
	r.anchorQPC(r.origin, testCaptureQPC)
	t.Cleanup(func() {
		r.close()
		s := r.stats
		if s.Frames != uint64(len(r.frames)) || s.SilentFrames > s.Frames ||
			s.Frames != s.RealFrames+s.PaddedFrames+s.SynthFrames ||
			r.committed != (s.Frames+s.GapFrames)*audio.FrameSamples {
			t.Fatalf("unbalanced cursor %d stats %+v", r.committed, s)
		}
	})
	return r
}

func (r *clockTrace) at(ms int) time.Time {
	return r.origin.Add(time.Duration(ms) * time.Millisecond)
}

func (r *clockTrace) empty(ms int) {
	r.t.Helper()
	if err := r.idle(r.at(ms)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *clockTrace) send(ms int, position uint64, n int, level float32, flags uint32) {
	r.t.Helper()
	pcm := make([]float32, n*2)
	for i := range pcm {
		pcm[i] = level
	}
	qpc := testCaptureQPC + position*qpcSecond/uint64(r.dsp.format.rate)
	if err := r.packet(r.at(ms), pcm, flags, position, qpc); err != nil {
		r.t.Fatal(err)
	}
}

func TestCaptureClockNoDoubleGap(t *testing.T) {
	r := traceCapture(t, 48000)
	r.send(0, 0, 480, .5, 0)
	r.empty(20)
	r.send(38, 480, 0, 0, 0)
	r.empty(39)
	if len(r.frames) != 0 || r.wait(r.at(39), time.Second) != time.Millisecond {
		t.Fatal("premature frame or reset deadline")
	}
	r.empty(40)
	r.empty(41)
	if len(r.frames) != 1 || r.frames[0][0] != .5 || !audio.IsExactSilence(r.frames[0][960:]) {
		t.Fatal("lost or repeated partial frame")
	}
	r.send(46, 480, 480, .9, captureSilent)
	r.empty(60)
	if r.stats.PaddedFrames != 1 || r.stats.SynthFrames != 1 {
		t.Fatal("old SILENT rearmed idle", r.stats)
	}
	// A half-overlap followed by another packet must emit exactly the
	// uncovered halves, without replaying the already synthesized range.
	pcm := make([]float32, audio.FrameFloats)
	pcm[0], pcm[960] = .8, .25
	if err := r.packet(r.at(62), pcm, 0, 1440, testCaptureQPC+300000); err != nil {
		t.Fatal(err)
	}
	r.send(64, 2400, 480, .125, 0)
	if len(r.frames) != 3 || r.frames[2][0] != .25 || r.frames[2][960] != .125 {
		t.Fatal("overlap did not deliver only the uncovered tail")
	}
	r.send(66, 2880, 960, 1, captureSilent)
	r.empty(86)
	if r.stats.RealFrames != 2 || r.stats.SilentFrames != 2 || r.stats.DroppedSamples != 960 ||
		!audio.IsExactSilence(r.frames[3]) {
		t.Fatal("SILENT or overlap accounting", r.stats)
	}
}

func TestCaptureClockSuccessfulReadAfterPause(t *testing.T) {
	for _, idleFirst := range []bool{true, false} {
		r := traceCapture(t, 48000)
		r.send(0, 0, 960, .5, 0)
		if idleFirst {
			r.empty(2000)
		}
		r.send(2000, 96000, 960, .25, 0)
		r.empty(2020)
		if len(r.gaps) != 1 || r.gaps[0] != 94 || r.stats.SynthFrames != 5 ||
			r.committed != 101*960 || r.frames[len(r.frames)-1][0] != .25 {
			t.Fatalf("idle first %v, gap %v, %+v", idleFirst, r.gaps, r.stats)
		}
		r.empty(2040)
		if r.committed != 102*960 {
			t.Fatal("reset deadline", r.stats)
		}
	}
}

func TestCaptureClockStoppedDeviceCounter(t *testing.T) {
	for _, ms := range []int{80, 2000} {
		for _, position := range []uint64{0, 960} {
			r := traceCapture(t, 48000)
			r.send(0, 0, 960, .5, 0)
			r.empty(ms)
			before := r.committed
			pcm := make([]float32, audio.FrameFloats)
			pcm[0] = .125
			qpc := testCaptureQPC + uint64(ms)*10000
			if err := r.packet(r.at(ms), pcm, 0, position, qpc); err != nil {
				t.Fatal(err)
			}
			if r.committed != before+960 || r.frames[len(r.frames)-1][0] != .125 {
				t.Fatalf("device position %d after %d ms, lost fresh packet: %+v", position, ms, r.stats)
			}
			// Some drivers repeatedly return position zero; advancing QPC
			// distinguishes a new packet from a duplicate.
			if err := r.packet(r.at(ms+1), pcm, 0, position, qpc); err != nil {
				t.Fatal(err)
			}
			if err := r.packet(r.at(ms+20), pcm, 0, position, qpc+200000); err != nil {
				t.Fatal(err)
			}
			if r.committed != before+1920 || r.stats.DroppedSamples != 960 {
				t.Fatal("duplicate confused with advancing QPC", r.stats)
			}
		}
	}
}

func TestCaptureClockStartupOverlap(t *testing.T) {
	r := traceCapture(t, 48000)
	r.empty(2000)
	if r.committed != 99*960 || r.stats.SynthFrames != 5 || r.stats.GapFrames != 94 {
		t.Fatal("startup idle", r.stats)
	}
	// A ready 200 ms buffer straddles the already committed cursor.
	pcm := make([]float32, audio.FrameFloats*10)
	pcm[0], pcm[len(pcm)-audio.FrameFloats] = .9, .125
	if err := r.packet(r.at(2000), pcm, 0, 0, testCaptureQPC+18_000_000); err != nil {
		t.Fatal(err)
	}
	if r.committed != 100*960 || r.stats.RealFrames != 1 || r.stats.DroppedSamples != 9*960 ||
		r.frames[len(r.frames)-1][0] != .125 {
		t.Fatal("startup backlog or double gap", r.stats)
	}
}

func TestCaptureClockTrustedDiscontinuity(t *testing.T) {
	r := traceCapture(t, 48000)
	r.send(0, 0, 480, .9, 0)
	r.send(20, 960, 960, .125, captureDiscontinuity)
	if len(r.frames) != 2 || !audio.IsExactSilence(r.frames[0]) || r.frames[1][0] != .125 ||
		r.stats.DroppedSamples != 480 {
		t.Fatal("discarded partial crossed discontinuity", r.stats)
	}
}

func TestCaptureClockRegressedPacketTail(t *testing.T) {
	r := traceCapture(t, 48000)
	r.send(20, 960, 960, .25, 0)
	// A packet beginning before the first anchor can still extend beyond
	// the committed cursor. Its covered prefix must not be replayed.
	pcm := make([]float32, 3*audio.FrameFloats)
	pcm[0], pcm[2*audio.FrameFloats] = .9, .5
	if err := r.packet(r.at(60), pcm, 0, 0, testCaptureQPC); err != nil {
		t.Fatal(err)
	}
	if len(r.frames) != 2 || r.stats.DroppedSamples != 1920 || r.frames[1][0] != .5 {
		t.Fatal("lost uncovered tail after position rollback", r.stats)
	}
}

func TestCaptureClockStaleAndUntrusted(t *testing.T) {
	r := traceCapture(t, 48000)
	r.send(0, 0, 480, .5, 0)
	r.send(1, 90, 960, 0, captureDiscontinuity|captureTimestampError)
	if len(r.frames) != 1 || !audio.IsExactSilence(r.frames[0]) || r.anchored {
		t.Fatal("untrusted packet joined old partial PCM")
	}
	r.send(2000, 960, 960, .5, 0)
	r.send(2001, 999, 960, .75, captureTimestampError)
	if r.stats.RealFrames != 1 || r.stats.DroppedSamples != 2400 {
		t.Fatal("late backlog emitted", r.stats)
	}
	r.empty(2001)
	r.send(2002, 96000, 960, .25, 0)
	if !r.anchored || r.frames[len(r.frames)-1][0] != .25 || r.stats.RealFrames != 2 {
		t.Fatal("could not recover trusted timestamp", r.stats)
	}
}

func TestCaptureClockReopen(t *testing.T) {
	r := traceCapture(t, 44100)
	r.send(0, 0, 441, .5, 0)
	r.close()
	r.empty(100)
	if r.stats.SynthFrames != 4 || r.stats.DroppedSamples != 480 ||
		r.wait(r.at(119), time.Second) != time.Millisecond {
		t.Fatal("lost cadence across device removal", r.stats)
	}
	if err := r.start(r.at(121), 48000, audio.StereoFLFR); err != nil {
		t.Fatal(err)
	}
	r.send(121, 0, 960, .125, 0)
	if r.committed != 6*960 || r.frames[5][0] != .125 {
		t.Fatal("first read after replacement", r.stats)
	}
}

func TestCaptureClockResamplerEdges(t *testing.T) {
	// The 12A filter bank handles 44.1/48/96 kHz. Include a supported
	// fractional legacy stream to check its linear adapter as well.
	for _, rate := range []int{44100, 48000, 96000, 88200} {
		r := traceCapture(t, rate)
		n := rate / 50
		for p := 0; p < n; p += 17 {
			r.send(p*1000/rate, uint64(p), min(17, n-p), .5, 0)
		}
		if r.accepted != 960 {
			t.Fatal("fractional packet drift", rate, r.accepted)
		}
		// A bypassed stream has already delivered the full frame at
		// the last packet. Other rates need one flush deadline first.
		before := len(r.frames)
		r.empty(60)
		if len(r.frames) != before+1 || r.stats.RealFrames != 1 || r.frames[0][950] < .4 ||
			r.dsp.resampler.Position() != (audio.SourcePosition{}) {
			t.Fatal("idle did not flush exactly once before reset", rate, r.stats)
		}
		if before == 0 {
			r.empty(80)
		}
		r.send(81, uint64(n+n/2), n, .5, 0)
		r.send(82, uint64(2*n+n/2), n-n/2, .5, 0)
		r.empty(123)
		if r.stats.RealFrames != 2 || r.stats.DroppedSamples != 480 || r.frames[2][950] < .4 {
			t.Fatal("incorrect trim after resampling", rate, r.stats)
		}
	}
	const delta = uint64(1)<<56 + 123
	want := delta/44100*48000 + delta%44100*48000/44100
	if captureScale(delta, 48000, 44100) != want ||
		captureScale(math.MaxUint64, 48000, 8000) != math.MaxUint64 {
		t.Fatal("overflow in device position conversion")
	}
}

func TestCaptureClockRevocation(t *testing.T) {
	r := traceCapture(t, 48000)
	revoked := errors.New("revoked")
	r.hooks.CheckActive = func() error {
		if len(r.frames) == 1 {
			return revoked
		}
		return nil
	}
	if err := r.packet(r.at(0), make([]float32, audio.FrameFloats*3), 0, 0, testCaptureQPC); !errors.Is(err, revoked) {
		t.Fatal("no per-frame check", err)
	}
	r.close()
	if err := r.idle(r.at(2000)); !errors.Is(err, revoked) || len(r.frames) != 1 || len(r.gaps) != 0 {
		t.Fatal("media committed after revocation")
	}
}
