package audio

import (
	"math"
	"testing"
)

// Use an independent source clock. With a zero initial position, the sum of
// milli-ppm corrections can be accumulated exactly over each test window.
// A fixed 50 ms measurement interval is coherent for every static test tone.
func measureTone(t *testing.T, fi, fo, hz, ppm int, steady bool) (gain, snr, image float64) {
	t.Helper()
	r := testSinc(t, fi, fo, Mono)
	r.SetDriftPPM(ppm)
	if steady {
		r.clock.current = int64(ppm) * 1000
	}
	const skip = 256
	count := fo / 20
	if steady && fi == 96000 {
		count = fo / 50
	}
	n := count + skip
	src := make([]float32, n*fi/fo+n/80+maxTaps)
	for i := range src {
		src[i] = float32(math.Sin(2 * math.Pi * float64(hz*i) / float64(fi)))
	}
	dst := make([]float32, n)
	res, err := r.Process(src, dst)
	if err != nil || res.ProducedFrames != n {
		t.Fatalf("tone %d: %+v %v", hz, res, err)
	}
	var signal, actual, residual, im, re float64
	var correction int64
	for i, v := range dst {
		seconds := (float64(i) + float64(correction)*1e-9) / float64(fo)
		ideal := math.Sin(2 * math.Pi * float64(hz) * seconds)
		u := int64(ppm) * 1000
		if !steady {
			ramp := int64(i+1) * 5_000_000 / int64(fo)
			u = min(ramp, max(-ramp, u))
		}
		correction += u
		if i < skip {
			continue
		}
		x := float64(v)
		signal += ideal * ideal
		actual += x * x
		residual += (x - ideal) * (x - ideal)
		if fi < fo {
			// The first image, including its fold about output Nyquist.
			s, c := math.Sincos(2 * math.Pi * float64((fi-hz)*i) / float64(fo))
			re += x * c
			im += x * s
		}
	}
	if hz*2 >= fo {
		// A nominally full-scale sinusoid can land exactly on output
		// Nyquist. Use input power as the reference even in that case.
		signal = float64(count) / 2
	}
	return 10 * math.Log10(actual/signal), 10 * math.Log10(signal/residual), 20 * math.Log10(2*math.Hypot(im, re)/float64(count))
}

func TestSincSpectrum(t *testing.T) {
	t.Log("gain is RMS relative to continuous ideal, SNR includes gain error. Discard 256 output frames, measure 50 ms passband / 20 ms stopband")
	for _, pair := range testDirections {
		fi, fo := pair[0], pair[1]
		ppms := []int{0}
		if fi == fo {
			ppms = []int{-500, 500}
		}
		for _, ppm := range ppms {
			for _, hz := range []int{20, 100, 1000, 5000, 10000, 15000, 18000, 19000, 19500, 19800, 20000} {
				gain, snr, image := measureTone(t, fi, fo, hz, ppm, false)
				t.Logf("%d→%d target %+d ppm %d Hz gain %+.7f dB SNR %.3f dB", fi, fo, ppm, hz, gain, snr)
				if fi < fo {
					t.Logf("image %.3f dB", image)
				}
				if !(math.Abs(gain) <= .01) || !(snr > 70) || fi < fo && !(image <= -90) {
					t.Errorf("%d→%d %+d ppm %d Hz passband or image failure", fi, fo, ppm, hz)
				}
				if ppm != 0 {
					gain, snr, _ = measureTone(t, fi, fo, hz, ppm, true)
					t.Logf("%d→%d steady %+d ppm %d Hz gain %+.7f dB SNR %.3f dB", fi, fo, ppm, hz, gain, snr)
					if !(math.Abs(gain) <= .01) || !(snr > 70) {
						t.Errorf("%d→%d %+d ppm %d Hz steady-state failure", fi, fo, ppm, hz)
					}
				}
			}
		}
	}
	for _, ppm := range []int{-5000, 0, 5000} {
		reverse := math.Inf(-1)
		for hz := 22050; hz <= 23950; hz += 100 {
			level, _, _ := measureTone(t, 48000, 44100, hz, ppm, true)
			if !(level <= -90) {
				t.Errorf("48→44.1 %d Hz %+d ppm stopband %.4f dB", hz, ppm, level)
			}
			reverse = max(reverse, level)
		}
		t.Logf("48000→44100 %+d ppm 22.05–23.95 kHz (100 Hz steps) worst %.5f dB", ppm, reverse)
		worst, freq := math.Inf(-1), 0
		for hz := 24500; hz <= 47000; hz += 50 {
			level, _, _ := measureTone(t, 96000, 48000, hz, ppm, true)
			if !(level <= -90) {
				t.Errorf("%d Hz %+d ppm stopband %.4f dB", hz, ppm, level)
			}
			if level > worst {
				worst, freq = level, hz
			}
			if hz == 30000 {
				t.Logf("96000→48000 %+d ppm 30 kHz fold %.5f dB", ppm, level)
			}
		}
		t.Logf("96000→48000 %+d ppm 24.5–47 kHz (50 Hz steps) worst %.5f dB at %d Hz", ppm, worst, freq)
	}
}
