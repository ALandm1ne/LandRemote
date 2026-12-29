// Package windisplay manages temporary display settings for the Windows console.
package windisplay

import (
	"errors"
	"fmt"
	"slices"

	"landremote/internal/rendezvous/displaywire"
)

var (
	ErrUnsupportedMode        = errors.New("unsupported physical display mode")
	ErrUnsupportedRefreshRate = errors.New("unsupported display refresh rate")
	ErrUnsupportedDPI         = errors.New("unsupported display DPI scale")
	ErrUnsupportedPlatform    = errors.New("display control requires Windows")
	ErrTargetNotFound         = errors.New("active display target not found")
)

type Mode struct {
	Width, Height, RefreshHz uint32
	RefreshNum, RefreshDen   uint32
	BitsPerPel, Rotation     uint32
}

type ResolutionOption = displaywire.ResolutionOption

type DPIScaleState struct {
	Supported                          bool
	CurrentPercent, RecommendedPercent uint32
	CurrentRel, MinRel, MaxRel         int32
	AvailablePercents                  []uint32
	Error                              string
}

type TargetIdentity struct {
	MonitorDevicePath, FriendlyName, GdiDeviceName string
	TargetID                                       uint32
	EDIDManufactureID, EDIDProductCodeID           uint16
}

type Snapshot struct {
	Target               TargetIdentity
	CurrentMode          Mode
	PositionX, PositionY int32
	Scaling              uint32
	SupportedModes       []Mode
	Resolutions          []ResolutionOption
	DPI                  DPIScaleState
	UserSID              string
}

type ApplyRequest struct {
	Width, Height, RefreshHz, DPIPercent                                uint32
	DPIRecommended, DPIAllowNearest, AllowUnsupportedResolutionFallback bool
}

type ApplyResult struct {
	AppliedMode                                   Mode
	AppliedDPI                                    DPIScaleState
	ResolutionChanged, RefreshChanged, DPIChanged bool
	DegradedReason                                string
	BaselineCaptured                              bool
	Snapshot                                      Snapshot
}

type RestoreResult struct {
	HadPending, Restored, ModeRestored, DPIRestored, AlreadyAtBaseline bool
	Snapshot                                                           Snapshot
}

// Backend resolves stable identities against the active topology on every call.
// SetDPI must check the expected user and percent-to-relative mapping at write time.
type Backend interface {
	QueryPrimary() (Snapshot, error)
	FindTarget(TargetIdentity) (Snapshot, error)
	SetMode(TargetIdentity, Mode) error
	SetDPI(target TargetIdentity, userSID string, percent uint32, rel int32) error
}

func QueryPrimary() (Snapshot, error) { return platformBackend{}.QueryPrimary() }

func sameMode(a, b Mode) bool {
	return a.Width == b.Width && a.Height == b.Height && a.RefreshHz == b.RefreshHz
}

func distance(a, b uint32) uint32 {
	if a > b {
		return a - b
	}
	return b - a
}

func closer(candidate, best, desired uint32) bool {
	d, b := distance(candidate, desired), distance(best, desired)
	return d < b || (d == b && candidate > best)
}

func ResolveMode(snap Snapshot, width, height, refreshHz uint32) (Mode, bool, error) {
	cur := snap.CurrentMode
	if (width == 0) != (height == 0) {
		return Mode{}, false, ErrUnsupportedMode
	}
	refreshOnly := width == 0 && height == 0
	if refreshOnly {
		if refreshHz == 0 {
			return cur, false, nil
		}
		width, height = cur.Width, cur.Height
	}
	var best Mode
	for _, m := range snap.SupportedModes {
		if m.Width != width || m.Height != height {
			continue
		}
		if best.Width == 0 || closer(m.RefreshHz, best.RefreshHz, cur.RefreshHz) {
			best = m
		}
		if refreshHz != 0 && m.RefreshHz == refreshHz {
			best = m
			break
		}
	}
	if best.Width == 0 {
		if refreshOnly {
			return Mode{}, false, ErrUnsupportedRefreshRate
		}
		return Mode{}, false, ErrUnsupportedMode
	}
	if refreshHz != 0 && best.RefreshHz != refreshHz {
		return Mode{}, false, ErrUnsupportedRefreshRate
	}
	if sameMode(best, cur) {
		return cur, false, nil
	}
	return best, true, nil
}

var scaleSteps = [...]uint32{100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500}

func decodeScale(minRel, currentRel, maxRel int32) (DPIScaleState, error) {
	rec := -int64(minRel)
	current, last := rec+int64(currentRel), rec+int64(maxRel)
	if rec < 0 || rec >= int64(len(scaleSteps)) || last < rec || last >= int64(len(scaleSteps)) {
		err := fmt.Errorf("%w: invalid Windows scale range min=%d current=%d max=%d", ErrUnsupportedDPI, minRel, currentRel, maxRel)
		return DPIScaleState{Error: err.Error()}, err
	}
	// Windows can retain an out-of-range offset after a resolution change.
	if current < 0 {
		current, currentRel = 0, minRel
	} else if current > last {
		current, currentRel = last, maxRel
	}
	return DPIScaleState{Supported: true, CurrentPercent: scaleSteps[current], RecommendedPercent: scaleSteps[rec],
		MinRel: minRel, CurrentRel: currentRel, MaxRel: maxRel, AvailablePercents: slices.Clone(scaleSteps[:last+1])}, nil
}

func ResolveDPI(dpi DPIScaleState, percent uint32, recommended, allowNearest bool) (uint32, int32, bool, error) {
	if !dpi.Supported {
		return 0, 0, false, fmt.Errorf("%w: %s", ErrUnsupportedDPI, dpi.Error)
	}
	legal, err := decodeScale(dpi.MinRel, dpi.CurrentRel, dpi.MaxRel)
	if err != nil {
		return 0, 0, false, err
	}
	if legal.CurrentPercent != dpi.CurrentPercent || legal.RecommendedPercent != dpi.RecommendedPercent || !slices.Equal(legal.AvailablePercents, dpi.AvailablePercents) {
		return 0, 0, false, fmt.Errorf("%w: inconsistent DPI scale table", ErrUnsupportedDPI)
	}
	if recommended {
		percent = dpi.RecommendedPercent
	} else if percent == 0 {
		percent = dpi.CurrentPercent
	}
	best := 0
	for i, p := range dpi.AvailablePercents {
		if closer(p, dpi.AvailablePercents[best], percent) {
			best = i
		}
	}
	target := dpi.AvailablePercents[best]
	if target != percent && !allowNearest {
		return 0, 0, false, fmt.Errorf("%w: %d%%", ErrUnsupportedDPI, percent)
	}
	rel := dpi.MinRel + int32(best)
	return target, rel, rel != dpi.CurrentRel, nil
}
