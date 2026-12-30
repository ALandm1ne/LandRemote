package winmedia

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestVideoAdaptiveFPSCap(t *testing.T) {
	var user atomic.Uint32
	var adaptive uint32
	ctl := SourceControl{FPSCap: &user, AutoFPSCap: func() uint32 { return adaptive }}
	for _, tc := range []struct {
		userCap, autoCap uint32
		want             int
	}{
		{0, 0, 120}, {0, 30, 30}, {30, 60, 30}, {90, 20, 20},
		{60, 1, MinFPSCap}, {0, 200, 120}, {60, 0, 60},
	} {
		user.Store(tc.userCap)
		adaptive = tc.autoCap
		if got := ctl.requestedFPS(120); got != tc.want {
			t.Errorf("user %d adaptive %d: got %d, want %d", tc.userCap, tc.autoCap, got, tc.want)
		}
	}
}

func TestBitrateInputs(t *testing.T) {
	for text, want := range map[string]uint32{"auto": 0, "AUTO": 0, "8": 8, "14": 14, "30": 30, "8m": 8, "30M": 30, "30Mbps": 30, "1": 1, "500mbps": 500} {
		got, err := ParseBitrate(text)
		if err != nil || got != want*Mbps {
			t.Fatalf("%q = %d, %v", text, got, err)
		}
	}
	for _, text := range []string{"0", "-1", "501", "500000000", "1.5", "", "30mMbps", "1MiB", "+8"} {
		if _, err := ParseBitrate(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
}
func TestBitrateBounds(t *testing.T) {
	for b, want := range map[uint32]uint32{1 * Mbps: 1 * Mbps, 37_500_000: 37_500_000, 37_500_001: 52_500_001, MaxBitrate: 515 * Mbps, ^uint32(0): 515 * Mbps} {
		if PeakBitrate(b) != want {
			t.Fatal(b, PeakBitrate(b))
		}
	}
	if resolveBitrate(8*Mbps, 0) != 8*Mbps || resolveBitrate(8*Mbps, 1) != MinAdaptiveBitrate || resolveBitrate(8*Mbps, ^uint32(0)) != MaxBitrate {
		t.Fatal("effective bounds")
	}
}

func TestBitrateAdaptive(t *testing.T) {
	for _, tc := range []struct{ base, cap, floor, want uint32 }{
		{0, 1, 0, 0},
		{200_000, 1, 200_000, 200_000},
		{8 * Mbps, 0, 300_000, 8 * Mbps},
		{8 * Mbps, 1, 300_000, 300_000},
		{8 * Mbps, 600_000, 300_000, 600_000},
		{8 * Mbps, 9 * Mbps, 300_000, 8 * Mbps},
	} {
		ctl := SourceControl{AutoBitrateCap: func() uint32 { return tc.cap }}
		if got := AdaptiveAutoBitrateFloor(tc.base); got != tc.floor {
			t.Errorf("base %d: floor %d, want %d", tc.base, got, tc.floor)
		}
		if got, uncapped := ctl.requestedBitrate(tc.base); got != tc.want || uncapped != (tc.want == tc.base) {
			t.Errorf("base %d cap %d: rate %d, uncapped %v", tc.base, tc.cap, got, uncapped)
		}
	}
	if resolveBitrate(8*Mbps, 600_000) != 600_000 {
		t.Fatal("encoder raised a sub-Mbps adaptive target")
	}
	for b, want := range map[uint32]string{
		0: "auto", 300_000: "300 kbps", 999_999: "999 kbps", Mbps: "1 Mbps",
		1_470_000: "1.5 Mbps", 30 * Mbps: "30 Mbps",
	} {
		if got := FormatBitrate(b); got != want {
			t.Errorf("FormatBitrate(%d) = %q, want %q", b, got, want)
		}
	}
}

func TestAutoBitrateBounds(t *testing.T) {
	for _, tc := range []struct {
		base, cap, floor, want uint32
	}{
		{0, Mbps, 0, 0},
		{3 * Mbps, Mbps, 3 * Mbps, 3 * Mbps},
		{8 * Mbps, Mbps, 4 * Mbps, 4 * Mbps},
		{50 * Mbps, 0, 10 * Mbps, 50 * Mbps},
		{50 * Mbps, 60 * Mbps, 10 * Mbps, 50 * Mbps},
		{50 * Mbps, 23 * Mbps, 10 * Mbps, 23 * Mbps},
		{50_300_000, 4 * Mbps, 10_060_000, 10_060_000},
	} {
		if got := AutoBitrateFloor(tc.base); got != tc.floor {
			t.Errorf("base %d: floor %d, want %d", tc.base, got, tc.floor)
		}
		if got := ResolveAutoBitrate(tc.base, tc.cap); got != tc.want {
			t.Errorf("base %d cap %d: got %d, want %d", tc.base, tc.cap, got, tc.want)
		}
	}
}

func TestBitrateSourceSelection(t *testing.T) {
	const base = 50 * Mbps
	var ctl SourceControl
	check := func(want uint32, uncapped bool) {
		t.Helper()
		if got, auto := ctl.requestedBitrate(base); got != want || auto != uncapped {
			t.Fatalf("got (%d, %t), want (%d, %t)", got, auto, want, uncapped)
		}
	}
	check(base, true)
	manual, limit := uint32(0), uint32(24*Mbps)
	ctl.AutoBitrateCap = func() uint32 {
		if manual != 0 {
			t.Fatal("manual mode consulted the congestion controller")
		}
		return limit
	}
	check(limit, false)
	ctl.Bitrate = func() uint32 { return manual }
	for _, manual = range []uint32{Mbps, base, 80 * Mbps} {
		check(manual, false)
	}
	manual = 0
	check(limit, false)
	limit = 0
	check(base, true)
}

func TestBitrateSteps(t *testing.T) {
	rates := []uint32{0, 8, 14, 30, 50, 100, 200, 300, 500}
	for i, b := range rates {
		if StepBitrate(b*Mbps, 1) != rates[min(i+1, len(rates)-1)]*Mbps || StepBitrate(b*Mbps, -1) != rates[max(i-1, 0)]*Mbps || StepBitrate(b*Mbps, 0) != 0 {
			t.Fatal(b)
		}
	}
	if StepBitrate(20*Mbps, 1) != 30*Mbps || StepBitrate(20*Mbps, -1) != 14*Mbps {
		t.Fatal("custom between presets")
	}
}

func TestBitrateDebounce(t *testing.T) {
	base := time.Unix(0, 0)
	d := bitrateDebounce{observed: 8 * Mbps}
	for _, step := range []struct {
		ms        int
		requested uint32
		apply     bool
	}{
		{0, 8, false}, {1, 14, false}, {200, 30, false}, {400, 50, false}, {649, 50, false}, {650, 50, true},
		{1000, 50, false}, {1100, 8, false}, {1350, 8, true}, {2000, 8, false},
	} {
		if got := d.ready(base.Add(time.Duration(step.ms)*time.Millisecond), step.requested*Mbps); got != step.apply {
			t.Fatalf("at %dms request %d: ready=%v", step.ms, step.requested, got)
		}
	}
}

func TestEffectiveCaptureFPS(t *testing.T) {
	for _, step := range []struct {
		w, h int
		cap  uint32
		want int
	}{{1280, 720, 0, 240}, {1280, 720, 15, 15}, {3840, 2160, 60, 60}, {3840, 2160, 30, 30}} {
		if got := EffectiveCaptureFPS(step.w, step.h, step.cap); got != step.want {
			t.Fatal(step, got)
		}
	}
	if ValidFPSCap(14) || ValidEncoderMode(2) {
		t.Fatal("invalid selection accepted")
	}
}
