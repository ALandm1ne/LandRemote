package audio

import (
	"math"
	"testing"
)

func benchmarkStereo(b *testing.B, fi, fo, ppm int, positions bool) {
	r := testSinc(b, fi, fo, StereoFLFR)
	r.SetDriftPPM(ppm)
	src := make([]float32, 2*(fi/50))
	for i := range len(src) / 2 {
		src[2*i] = float32(.8 * math.Sin(2*math.Pi*1000*float64(i)/float64(fi)))
		src[2*i+1] = float32(.5 * math.Cos(2*math.Pi*17000*float64(i)/float64(fi)))
	}
	dst := make([]float32, 2*(fo/50+16))
	edges := make([]SourcePosition, len(dst)/2+1)
	for range 8 {
		if _, err := r.Process(src, dst); err != nil {
			b.Fatal(err)
		}
	}
	var frames int64
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var res ResampleResult
		var err error
		if positions {
			res, err = r.ProcessWithPositions(src, dst, edges)
		} else {
			res, err = r.Process(src, dst)
		}
		if err != nil || res.AcceptedFrames != len(src)/2 || res.ProducedFrames == 0 {
			b.Fatal(res, err)
		}
		frames += int64(res.ProducedFrames)
	}
	b.StopTimer()
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(frames), "ns/frame")
}

func BenchmarkSinc192(b *testing.B)          { benchmarkStereo(b, 44100, 48000, 0, false) }
func BenchmarkSinc192Positions(b *testing.B) { benchmarkStereo(b, 44100, 48000, 0, true) }
func BenchmarkSinc96(b *testing.B)           { benchmarkStereo(b, 48000, 48000, 500, false) }
func BenchmarkSinc96Positions(b *testing.B)  { benchmarkStereo(b, 48000, 48000, 500, true) }
func BenchmarkBypass(b *testing.B)           { benchmarkStereo(b, 48000, 48000, 0, false) }
func BenchmarkBypassPositions(b *testing.B)  { benchmarkStereo(b, 48000, 48000, 0, true) }
