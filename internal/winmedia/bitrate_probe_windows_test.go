//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// Count elementary-stream bytes over media time, not encode wall time. Reuse
// the same changing NV12 sequence across phases. Discard old in-flight AUs,
// the startup IDR, and one second of rate-control warmup on each change.
type rateProbe struct {
	w, h   int
	frames [][]byte
	out    []byte
	frame  int64
}

func newRateProbe(w, h int) *rateProbe {
	r := rand.NewChaCha8([32]byte{})
	// Full-amplitude white noise exceeds the quantizer floor even at 4M.
	// Limit the noise amplitude (not the motion) so both low and high targets are reachable.
	p := &rateProbe{w: w, h: h, out: make([]byte, MaxAU)}
	for range 16 {
		b := make([]byte, FrameBytes(w, h))
		r.Read(b)
		for i := range b {
			b[i] = 96 + (b[i] >> 2)
		}
		p.frames = append(p.frames, b)
	}
	return p
}

func (p *rateProbe) pattern(b []byte, frame uint32) { copy(b, p.frames[int(frame)%len(p.frames)]) }

type rateReading struct {
	mbps           float64
	profile, level byte // from the actual SPS, not the requested media type
}

func (p *rateProbe) measure(t *testing.T, enc *transform) rateReading {
	t.Helper()
	const units = 10_000_000 // MF ticks/s
	const warmup, count = FPS, 2 * FPS
	start := p.frame
	begin, end := (start+warmup)*units/FPS, (start+warmup+count)*units/FPS
	var bytes int64
	var result rateReading
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		ok, err := enc.push(p.frames[p.frame%int64(len(p.frames))], p.frame*units/FPS, p.frame == start)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			p.frame++
		}
		n, pts, err := enc.pop(p.out)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 && pts >= start*units/FPS && result.level == 0 {
			h, err := enc.header()
			if err != nil {
				t.Fatal(err)
			}
			var norm normalizer
			if err := norm.header(h); err != nil {
				t.Fatal(err)
			}
			if _, err := norm.sample(p.out[:n]); err != nil {
				t.Fatal(err)
			}
			if len(norm.sps) >= 4 {
				result.profile, result.level = norm.sps[1], norm.sps[3]
			}
		}
		if n > 0 && pts >= end {
			if bytes == 0 || result.level == 0 {
				t.Fatalf("%s missing measured AUs or SPS", enc.Name)
			}
			result.mbps = float64(bytes*8) / Mbps / (float64(end-begin) / units)
			return result
		}
		if n > 0 && pts >= begin {
			bytes += int64(n)
		}
		if !ok && n == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatalf("%s stalled measuring media frames %d..%d", enc.Name, start, p.frame)
	return rateReading{}
}

// Diagnostic: exercise the old property writes on this driver. A different
// driver *may* honor (or reject) them; neither result is a production contract.
func TestEncoderBitrateProbe(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	e, err := openEncoder(Width, Height, FPS, 20*Mbps, true)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	p := newRateProbe(Width, Height)
	t.Logf("%s start 20M: %.2f Mbit/s", e.Name, p.measure(t, e).mbps)
	for _, flush := range []bool{false, true} {
		for _, rate := range []uint32{4, 40} {
			if err := testLiveBitrate(e, rate*Mbps, flush); err != nil {
				t.Logf("SetValue(%dM), flush=%v: %v", rate, flush, err)
				return
			}
			t.Logf("SetValue(%dM) S_OK, flush=%v: %.2f Mbit/s", rate, flush, p.measure(t, e).mbps)
		}
	}
}

// Reopen on the intended backend. A missing dedicated MFT may skip the hardware
// fixture at baseline, but losing one at a higher preset is a regression.
func (p *rateProbe) measureOpen(t *testing.T, path string, rate uint32) float64 {
	t.Helper()
	e, err := openEncoder(p.w, p.h, FPS, rate*Mbps, path == "hardware")
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if !strings.HasPrefix(e.Name, path) {
		if rate == 4 && path == "hardware" {
			t.Skipf("no working hardware encoder: %s", e.Name)
		}
		t.Fatalf("%dM unexpectedly switched to %s", rate, e.Name)
	}
	r := p.measure(t, e)
	limit := uint32(240 * Mbps)
	if r.profile == 100 {
		limit = 300 * Mbps
	}
	if e.bitrateLimit != limit {
		t.Fatalf("reported limit %d disagrees with SPS profile %d", e.bitrateLimit, r.profile)
	}
	t.Logf("%s, %dx%d@%d (SPS profile=%d level=%d), requested %dM, target %dM: %.2f Mbit/s", e.Name, p.w, p.h, FPS, r.profile, r.level, rate, min(rate*Mbps, limit)/Mbps, r.mbps)
	return r.mbps
}

func TestEncoderBitratePresets(t *testing.T) {
	for _, path := range []string{"hardware", "software"} {
		t.Run(path, func(t *testing.T) {
			if err := start(); err != nil {
				t.Fatal(err)
			}
			defer stop()
			// Compare the two rates on the same reachable noise workload.
			p := newRateProbe(Width, Height)
			low := p.measureOpen(t, path, 4)
			high := p.measureOpen(t, path, 40)
			if high < 2.5*low {
				t.Fatalf("40M = %.2f vs 4M = %.2f Mbit/s", high, low)
			}
			// At the acceptance resolution, verify type setup, backend, valid SPS
			// and real output at every high preset. VBR is not a throughput floor.
			p = newRateProbe(2560, 1600)
			for _, rate := range []uint32{50, 100, 300, 500} {
				p.measureOpen(t, path, rate)
			}
		})
	}
}
