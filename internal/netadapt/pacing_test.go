package netadapt

import (
	"math"
	"testing"
	"time"

	"landremote/internal/media"
)

func TestPacingWindow(t *testing.T) {
	for _, target := range []uint32{0, 20_000_000, 60_000_000} {
		for packets, want := range map[int]time.Duration{
			0: 0, 8: 0, 9: 500 * time.Microsecond, 24: time.Millisecond,
			25: 2400 * time.Microsecond, 105: 10400 * time.Microsecond, 160: 12 * time.Millisecond,
		} {
			if got := PacingWindow(packets, packets*1100, 120, target); got != want {
				t.Errorf("LAN pacing %d packets at %d bps = %v, want %v", packets, target, got, want)
			}
		}
	}
	for _, tc := range []struct {
		packets, bytes int
		target         uint32
		want           time.Duration
	}{
		{0, 0, 1_000_000, 0},
		{2, 64, 5_000_000, time.Millisecond},
		{6, 6000, 1_000_000, 32 * time.Millisecond},
		{20, 15000, 5_000_000, 16 * time.Millisecond},
		{120, 135000, 1_000_000, 60 * time.Millisecond},
		{math.MaxInt, math.MaxInt, 1, 60 * time.Millisecond},
	} {
		if got := PacingWindow(tc.packets, tc.bytes, 60, tc.target); got != tc.want {
			t.Errorf("pacing %+v = %v", tc, got)
		}
	}
}

func TestAdmitAU(t *testing.T) {
	for _, tc := range []struct {
		size, queued int
		key          bool
		rate         uint32
		want         bool
	}{
		{64 << 10, 64 << 10, false, 1_000_000, true},
		{64<<10 + 1, 64 << 10, false, 1_000_000, false},
		{125000, 31250, false, 5_000_000, true},
		{125000, 31251, false, 5_000_000, false},
		{media.MaxAU, media.MaxAU, true, 300_000, true},
		{media.MaxAU + 1, 0, true, 300_000, false},
		{media.MaxAU, media.MaxAU, false, 0, true},
		{0, 0, true, 1_000_000, false},
		{1, math.MaxInt, false, math.MaxUint32, false},
		{1, -1, false, 1_000_000, false},
	} {
		if got := AdmitAU(tc.size, tc.key, tc.queued, tc.rate, 60); got != tc.want {
			t.Errorf("AdmitAU %+v = %v", tc, got)
		}
	}
}
