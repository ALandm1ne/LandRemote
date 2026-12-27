package audio

import (
	"errors"
	"math"
	"math/rand"
	"slices"
	"testing"
)

func TestSincChunkPartition(t *testing.T) {
	rng := rand.New(rand.NewSource(507))
	src := make([]float32, 2*5107)
	for i := range src {
		src[i] = 2*rng.Float32() - 1
	}
	// Control changes are tied to output indices, independent of input
	// partition, empty pulls, and destination capacity.
	for _, pair := range testDirections {
		run := func(chunk int) ([]float32, SourcePosition) {
			r := testSinc(t, pair[0], pair[1], StereoFLFR)
			dst := make([]float32, 2*12000)
			edges := make([]SourcePosition, 12001)
			var got []float32
			left := src
			for len(left) > 0 {
				in, out := chunk, chunk
				if chunk == 0 {
					in, out = rng.Intn(491), 1+rng.Intn(101)
				}
				cycle := len(got) / 2 / 317
				r.SetDriftPPM([]int{0, 500, -100, 1000, -5000, 0}[cycle%6])
				out = min(out, 317-len(got)/2%317)
				start := r.Position()
				res, err := r.ProcessWithPositions(left[:min(len(left), 2*in)], dst[:2*out], edges[:out+1])
				if err != nil || edges[0] != start || edges[res.ProducedFrames] != r.Position() {
					t.Fatal(res, err)
				}
				if in != 0 && res.AcceptedFrames == 0 && res.ProducedFrames == 0 {
					t.Fatal("no progress")
				}
				left = left[2*res.AcceptedFrames:]
				got = append(got, dst[:2*res.ProducedFrames]...)
			}
			for {
				cycle := len(got) / 2 / 317
				r.SetDriftPPM([]int{0, 500, -100, 1000, -5000, 0}[cycle%6])
				out := min(max(1, chunk), 317-len(got)/2%317)
				res, err := r.Flush(dst[:2*out])
				if err != nil {
					t.Fatal(err)
				}
				if res.ProducedFrames == 0 {
					break
				}
				got = append(got, dst[:2*res.ProducedFrames]...)
			}
			return got, r.Position()
		}
		want, pos := run(len(src) / 2)
		for _, chunk := range []int{1, 113, 0} {
			got, end := run(chunk)
			if !slices.Equal(got, want) || end != pos {
				t.Fatalf("%v chunk %d: %d/%d samples, end %v/%v", pair, chunk, len(got), len(want), end, pos)
			}
		}
	}
}

func TestSincBypassBits(t *testing.T) {
	r := testSinc(t, 48000, 48000, StereoFLFR)
	pattern := []float32{math.Float32frombits(1 << 31), 0, math.SmallestNonzeroFloat32, -math.SmallestNonzeroFloat32, 1.0 / (1 << 23), -1.0 / (1 << 23), 1.75, -2}
	src := slices.Repeat(pattern, 1351)
	dst := make([]float32, len(src))
	edges := make([]SourcePosition, len(src)/2+1)
	res, err := r.ProcessWithPositions(src, dst, edges)
	if err != nil || res.ProducedFrames != len(src)/2 || r.DelayFrames() != 0 || r.Stats().InputOverload != 2*1351 {
		t.Fatal(res, err, r.Stats())
	}
	for i, x := range src {
		if math.Float32bits(dst[i]) != math.Float32bits(x) || edges[i/2] != (SourcePosition{Frame: int64(i / 2)}) {
			t.Fatal(i, x, dst[i])
		}
	}
	if edges[len(src)/2] != r.Position() {
		t.Fatal("missing terminal edge")
	}
	r.Reset()
	for i := range src {
		src[i] = .5
	}
	for range 5 {
		if _, err := r.Process(src[:FrameFloats], dst); err != nil {
			t.Fatal(err)
		}
	}
	r.SetDriftPPM(500)
	start := r.Position()
	res, err = r.ProcessWithPositions(src[:FrameFloats], dst, edges)
	if err != nil || res.ProducedFrames != FrameSamples-48 || res.NeedInputFrames != 1 || edges[0] != start || r.DelayFrames() != 48 {
		t.Fatal("FIR entry", res, err)
	}
	for _, x := range dst[:res.ProducedFrames*2] {
		if math.Abs(float64(x)-.5) > 2e-6 {
			t.Fatal("bypass lost history", x)
		}
	}
	r.SetDriftPPM(0)
	if _, err = r.Process(src[:FrameFloats], dst); err != nil || r.clock.current != 0 || r.Position().Rem == 0 || r.DelayFrames() != 48 {
		t.Fatal("fractional settling", r.Position(), r.DelayFrames(), err)
	}
}

func TestSincFlushReset(t *testing.T) {
	for _, pair := range testDirections {
		fi, fo := pair[0], pair[1]
		r := testSinc(t, fi, fo, Mono)
		m := r.table.key.taps / 2
		for _, n := range []int{0, 1, m - 1, m, m + 1, 2*m - 1, 2 * m, 2*m + 1, 147, 160, fi} {
			r.Reset()
			src := make([]float32, n)
			for i := range src {
				src[i] = 1
			}
			dst := make([]float32, fo+1)
			res, err := r.Process(src, dst)
			if err != nil || res.AcceptedFrames != n || res.NeedInputFrames < 1 {
				t.Fatal(pair, n, res, err)
			}
			if n <= r.DelayFrames() && res.ProducedFrames != 0 {
				t.Fatal("premature right zero padding")
			}
			count := res.ProducedFrames
			for {
				res, err = r.Flush(dst[:3])
				if err != nil || res.AcceptedFrames != 0 || res.NeedInputFrames != 0 {
					t.Fatal(res, err)
				}
				count += res.ProducedFrames
				if res.ProducedFrames == 0 {
					break
				}
			}
			if want := (n*fo + fi - 1) / fi; count != want {
				t.Fatalf("%v %d input: got %d want %d", pair, n, count, want)
			}
			if res, err = r.Flush(dst); err != nil || res.ProducedFrames != 0 {
				t.Fatal("duplicate tail")
			}
			if _, err = r.Process(nil, dst); !errors.Is(err, ErrResamplerDrained) {
				t.Fatal("expected drained error", err)
			}
		}
		r.Reset()
		r.SetDriftPPM(-500)
		if _, err := r.Process([]float32{1}, nil); err != nil {
			t.Fatal(err)
		}
		r.Reset()
		if !IsExactSilence(r.ring) || r.clock.current != 0 || r.clock.target != 0 || r.Position() != (SourcePosition{}) || r.Stats() != (ResamplerStats{}) {
			t.Fatal("residual state")
		}
		if res, err := r.Flush(make([]float32, 128)); err != nil || res.ProducedFrames != 0 {
			t.Fatal("reset flushed revoked frames")
		}
	}
}

func TestSincPeakAndValidation(t *testing.T) {
	for _, cfg := range []ResampleConfig{{48000, 0, Mono, Mono}, {-1, 48000, Mono, Mono}, {48000, 48000, Unknown, Mono}, {48000, 48000, Mono, 255}} {
		if _, err := NewResampler(cfg); err == nil {
			t.Fatal("invalid config accepted", cfg)
		}
	}
	r := testSinc(t, 48000, 44100, StereoFLFR)
	src := make([]float32, 512)
	dst := make([]float32, 512)
	for _, args := range [][2][]float32{{src[:1], dst}, {src, dst[:1]}, {src[:64], src[60:]}, {src[2:], src[:4]}} {
		if _, err := r.Process(args[0], args[1]); err == nil {
			t.Fatal("invalid buffers")
		}
	}
	if _, err := r.ProcessWithPositions(src, dst, make([]SourcePosition, 256)); err == nil || r.accepted != 0 {
		t.Fatal("short positions")
	}
	// Align signs with a complete FIR row. The overshoot must be preserved
	// for the final device limiter, separately from source overload.
	peak := testSinc(t, 96000, 48000, Mono)
	for i, h := range peak.table.coeff[:192] {
		src[i+1] = float32(math.Copysign(1, float64(h)))
	}
	res, err := peak.Process(src, dst)
	if err != nil || res.ProducedFrames <= 48 || dst[48] < 1.5 || peak.Stats().FilterPeaks == 0 || peak.Stats().InputOverload != 0 {
		t.Fatal("unexpected clipping", peak.Stats(), dst[48], err)
	}
}

func TestSincAllocs(t *testing.T) {
	for _, rates := range [][3]int{{44100, 48000, 0}, {48000, 48000, 500}, {48000, 48000, 0}} {
		r := testSinc(t, rates[0], rates[1], StereoFLFR)
		r.SetDriftPPM(rates[2])
		src, dst := make([]float32, 2*128), make([]float32, 2*160)
		edges := make([]SourcePosition, 161)
		for _, positions := range []bool{true, false} {
			a := testing.AllocsPerRun(20, func() {
				var res ResampleResult
				var err error
				if positions {
					res, err = r.ProcessWithPositions(src, dst, edges)
				} else {
					res, err = r.Process(src, dst)
				}
				if err != nil || res.ProducedFrames == 0 || res.AcceptedFrames != 128 {
					t.Fatal(res, err)
				}
			})
			if a != 0 {
				t.Fatalf("%v positions=%t allocated %.2f", rates, positions, a)
			}
		}
	}
}
