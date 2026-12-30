package winmedia

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	EncoderModeAuto uint32 = iota
	EncoderModeSoftware
)
const MaxUserBitrateMbps = 300

func ValidEncoderMode(mode uint32) bool {
	return mode == EncoderModeAuto || mode == EncoderModeSoftware
}

func ParseEncoderMode(name string) (uint32, bool) {
	switch name {
	case "auto":
		return EncoderModeAuto, true
	case "software":
		return EncoderModeSoftware, true
	default:
		return 0, false
	}
}
func ValidFPSCap(cap uint32) bool { return cap == 0 || (cap >= MinFPSCap && cap <= MaxFPSCap) }

func (ctl SourceControl) requestedFPS(fps int) int {
	if ctl.FPSCap != nil {
		if cap := ctl.FPSCap.Load(); cap != 0 {
			fps = min(fps, int(cap))
		}
	}
	if ctl.AutoFPSCap != nil {
		if cap := ctl.AutoFPSCap(); cap != 0 {
			fps = min(fps, max(MinFPSCap, int(cap)))
		}
	}
	return fps
}

func EffectiveCaptureFPS(w, h int, cap uint32) int {
	return EffectiveCaptureFPSForLevel(w, h, cap, MaxH264Level)
}
func EffectiveCaptureFPSForLevel(w, h int, cap uint32, maxLevel int) int {
	fps := CaptureFPSForLevel(w, h, maxLevel)
	if cap != 0 {
		fps = min(fps, int(cap))
	}
	return fps
}

const Mbps = 1_000_000
const MaxBitrate = 500 * Mbps
const MinAdaptiveBitrate = 300_000

const hdrMaxTarget = 32 * Mbps

// Main Tier 5.1. Initialization and live rate changes share the same
// five-frame buffer and 15% peak allowance, rounded up in bits.
func hdrRate(fps int, request uint32) (target, peak, vbv uint32) {
	if fps < MinFPSCap || fps > 60 {
		return 0, 0, 0
	}
	target = min(request, hdrMaxTarget)
	peak = uint32(min((uint64(target)*115+99)/100, 38*Mbps))
	vbv = uint32(min((5*uint64(peak)+uint64(fps)-1)/uint64(fps), 38*Mbps))
	return
}

func ParseBitrate(s string) (uint32, error) {
	text := strings.ToLower(strings.TrimSpace(s))
	if text == "auto" {
		return 0, nil
	}
	digits := strings.TrimSuffix(text, "m")
	// Strip exactly one suffix, and accept decimal digits only.
	if strings.HasSuffix(text, "mbps") {
		digits = strings.TrimSuffix(text, "mbps")
	}
	n, err := strconv.ParseUint(digits, 10, 16)
	if err != nil || n < 1 || n > 500 {
		return 0, fmt.Errorf("invalid bitrate %q: expected auto or integer 1..500 Mbps", s)
	}
	return uint32(n) * Mbps, nil
}
func FormatBitrate(b uint32) string {
	switch {
	case b == 0:
		return "auto"
	case b < Mbps:
		return fmt.Sprintf("%d kbps", b/1000)
	case b%Mbps != 0:
		return fmt.Sprintf("%.1f Mbps", float64(b)/Mbps)
	}
	return fmt.Sprintf("%d Mbps", b/Mbps)
}
func StepBitrate(b uint32, dir int) uint32 {
	presets := [...]uint32{8, 14, 30, 50, 100, 200, 300, 500}
	if dir > 0 {
		for _, p := range presets {
			if p*Mbps > b {
				return p * Mbps
			}
		}
		return MaxBitrate
	}
	if dir < 0 {
		for i := len(presets) - 1; i >= 0; i-- {
			if p := presets[i] * Mbps; p < b {
				return p
			}
		}
	}
	return 0
}

// The 15 Mbps increment only applies strictly above the 37.5 Mbps threshold.
func PeakBitrate(b uint32) uint32 {
	b = min(b, MaxBitrate)
	if b > 37_500_000 {
		return b + 15*Mbps
	}
	return b
}
func resolveBitrate(auto, manual uint32) uint32 {
	if manual == 0 {
		return auto
	}
	return min(max(manual, MinAdaptiveBitrate), MaxBitrate)
}

// AutoBitrateFloor preserves desktop detail without raising a small source target.
func AutoBitrateFloor(baseAuto uint32) uint32 {
	return min(baseAuto, max(4*Mbps, baseAuto/5))
}

// ResolveAutoBitrate applies a congestion cap to the source's pixel-rate curve.
func ResolveAutoBitrate(baseAuto, cap uint32) uint32 {
	if cap == 0 {
		return baseAuto
	}
	return min(baseAuto, max(cap, AutoBitrateFloor(baseAuto)))
}

// AdaptiveAutoBitrateFloor allows the bandwidth controller to keep a
// constrained link usable without raising a smaller source target.
func AdaptiveAutoBitrateFloor(baseAuto uint32) uint32 {
	return min(baseAuto, MinAdaptiveBitrate)
}

func ResolveAdaptiveAutoBitrate(baseAuto, cap uint32) uint32 {
	if cap == 0 {
		return baseAuto
	}
	return min(baseAuto, max(cap, AdaptiveAutoBitrateFloor(baseAuto)))
}

func (ctl SourceControl) requestedBitrate(baseAuto uint32) (bps uint32, uncappedAuto bool) {
	if ctl.Bitrate != nil {
		if manual := ctl.Bitrate(); manual != 0 {
			return resolveBitrate(baseAuto, manual), false
		}
	}
	if ctl.AutoBitrateCap != nil {
		bps = ResolveAdaptiveAutoBitrate(baseAuto, ctl.AutoBitrateCap())
		return bps, bps == baseAuto
	}
	return baseAuto, true
}

// RTCP reannounces once a second, but also sends immediately on each shortcut.
// Apply only the last selection after a short quiet period; a steady (possibly
// rejected) request is not a reason to open the same transform every frame.
const bitrateQuietPeriod = 250 * time.Millisecond

type bitrateDebounce = preferenceDebounce[uint32]

type preferenceDebounce[T comparable] struct {
	observed T
	since    time.Time
}

func (d *preferenceDebounce[T]) ready(now time.Time, requested T) bool {
	if requested != d.observed {
		d.observed, d.since = requested, now
		return false
	}
	if d.since.IsZero() || now.Sub(d.since) < bitrateQuietPeriod {
		return false
	}
	d.since = time.Time{}
	return true
}
