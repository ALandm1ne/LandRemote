//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyboardOwnership(t *testing.T) {
	if stage := testKeyboardRoute(); stage != 0 {
		t.Fatalf("pure routing stage %d", stage)
	}
}

// Exercise the production update loop (feedback -> debounce -> MFT -> normalizer)
// using only changing synthetic NV12. Measure encoded AUs over their 90 kHz
// media timestamps, excluding the restart IDR and one second of warmup.
func TestSyntheticEncoderSetBitrate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	rates := []uint32{20 * Mbps, 4 * Mbps, 40 * Mbps, 0} // end by restoring auto
	// Hold the pixel rate constant so Auto remains the 720p60 baseline.
	var fpsCap atomic.Uint32
	fpsCap.Store(60)
	var measured []float64
	var force atomic.Bool
	p := newRateProbe(Width, Height)
	want, active := 0, -1
	var first, begin uint32
	var fresh, measuring, expectIDR bool
	var bytes int
	err := runSource(ctx, "pattern", &force, func(s Sample) error {
		// Ignore the old encoder during the debounce interval.
		if active != want {
			return nil
		}
		if fresh {
			if expectIDR && !Keyframe(s.Data) {
				t.Fatal("first AU after open is not an IDR")
			}
			first, fresh = s.Stamp, false
		}
		if s.Stamp-first < 90_000 {
			return nil
		}
		if !measuring {
			begin, measuring = s.Stamp, true
		}
		if dt := s.Stamp - begin; dt >= 135_000 {
			rate := float64(bytes*8) * 90_000 / float64(dt) / Mbps
			t.Logf("%s: %.2f encoded Mbit/s", FormatBitrate(rates[want]), rate)
			measured = append(measured, rate)
			if want == len(rates)-1 {
				return context.Canceled
			}
			want++
		} else {
			bytes += len(s.Data)
		}
		return nil
	}, func(s string) {
		t.Log(s)
		opened := strings.HasPrefix(s, "encoder:")
		if opened || strings.HasPrefix(s, "encoder reconfigured:") {
			active, fresh, measuring, bytes = want, true, false, 0
			// A live rate change preserves the GOP. Start the same measurement
			// interval at the next AU without requiring an unsolicited IDR.
			expectIDR = opened
		}
	}, SourceControl{FPSCap: &fpsCap, Bitrate: func() uint32 { return rates[want] }}, p.pattern)
	if !errors.Is(err, context.Canceled) || len(measured) != len(rates) {
		t.Fatalf("rates %v: %v", measured, err)
	}
	base, low, high, auto := measured[0], measured[1], measured[2], measured[3]
	if low <= 0 || base < low*1.8 || high < low*2.5 || auto <= 0 || high < auto*1.8 {
		t.Fatalf("no effective 20M -> 4M -> 40M -> auto transition: %v Mbit/s", measured)
	}
}

func TestSyntheticEncoderMediaControls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var cap, mode atomic.Uint32
	var force atomic.Bool
	// Each replacement must start with an IDR. Use its actual capture timestamps
	// to verify the new ticker as well as the encoder format reported at open.
	var opened int
	var first uint32
	var samples int
	err := runSource(ctx, "pattern", &force, func(s Sample) error {
		if samples == 0 {
			if !Keyframe(s.Data) {
				t.Fatal("encoder replacement did not start with IDR")
			}
			first = s.Stamp
		}
		samples++
		switch opened {
		case 1:
			cap.Store(15)
			mode.Store(EncoderModeSoftware)
		case 2:
			if samples >= 6 {
				if s.Stamp-first < 25000 {
					t.Fatalf("15 fps cap not reflected in capture timestamps: %d", s.Stamp-first)
				}
				cap.Store(30)
				mode.Store(EncoderModeAuto)
			}
		case 3:
			return context.Canceled
		}
		return nil
	}, func(line string) {
		if !strings.HasPrefix(line, "encoder:") {
			return
		}
		opened++
		samples = 0
		switch opened {
		case 2:
			if strings.Contains(line, "encoder: hardware") || !strings.Contains(line, "@15,") {
				t.Fatal(line)
			}
		case 3:
			if !strings.Contains(line, "@30,") {
				t.Fatal(line)
			}
		}
	}, SourceControl{FPSCap: &cap, EncoderMode: &mode}, Pattern)
	if !errors.Is(err, context.Canceled) || opened != 3 {
		t.Fatal(opened, err)
	}
}
