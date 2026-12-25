package windisplay

import (
	"errors"
	"strings"
)

const (
	suppliedConfig           = 0x20
	validateConfig           = 0x40
	applyConfig              = 0x80
	allowChanges             = 0x400
	superScreenValidateFlags = suppliedConfig | allowChanges | validateConfig
	superScreenApplyFlags    = suppliedConfig | allowChanges | applyConfig
)

const targetForcedAvailabilitySystem uint32 = 0x10 // DISPLAYCONFIG_TARGET_FORCED_AVAILABILITY_SYSTEM

type TopologyPath struct {
	TargetIdentity                             TargetIdentity
	AdapterLUID                                AdapterLUID
	SourceID, TargetID, OutputTechnology       uint32
	TargetStatus                               uint32 `json:",omitempty"`
	IsVirtual, IsPrimary                       bool
	IsSudoVDA                                  bool `json:",omitempty"`
	Mode                                       Mode
	PositionX, PositionY                       int32
	Rotation, Scaling, CloneGroup, PixelFormat uint32
	Scanline                                   uint32
}
type TopologySnapshot struct{ Paths []TopologyPath }
type TopologyBackend interface {
	QueryActiveTopology() (TopologySnapshot, error)
	ApplyVirtualOnly(VirtualTarget, Mode) error
	RestoreTopology(TopologySnapshot) (bool, error)
	QueryVirtualTarget(VirtualTarget) (Snapshot, error)
	SetVirtualMode(VirtualTarget, Mode) error
	SetVirtualDPI(VirtualTarget, string, uint32, int32) error
}
type platformTopologyBackend struct{}

// CCD can keep a system-forced fallback on a hardware or virtual adapter.
// Preserve the adapter type for render GPU selection and the full snapshot
// for strict physical restore verification.
func (p TopologyPath) isGhost() bool {
	return p.TargetStatus&targetForcedAvailabilitySystem != 0 ||
		(p.IsVirtual && p.IsSudoVDA && p.TargetIdentity.MonitorDevicePath == "")
}

func (p TopologyPath) isLivePhysical() bool {
	return !p.IsVirtual && !p.isGhost()
}

func (s TopologySnapshot) liveOutputCount() int {
	n := 0
	for _, p := range s.Paths {
		if !p.isGhost() {
			n++
		}
	}
	return n
}

func (s TopologySnapshot) physicalCount() int {
	n := 0
	for _, p := range s.Paths {
		if p.isLivePhysical() {
			n++
		}
	}
	return n
}

func (p TopologyPath) matchesVirtual(v VirtualTarget) bool {
	return !p.isGhost() && virtualMatch(v, p.AdapterLUID, p.TargetID, p.TargetIdentity.MonitorDevicePath)
}

func virtualMatch(v VirtualTarget, adapter AdapterLUID, id uint32, path string) bool {
	// Only fall back to the CCD endpoint before a device path is known.
	if v.MonitorDevicePath != "" {
		return strings.EqualFold(v.MonitorDevicePath, path)
	}
	return v.AdapterLUID == adapter && v.TargetID == id
}

func physicalRank(want, got TargetIdentity) int {
	if want.MonitorDevicePath != "" && strings.EqualFold(want.MonitorDevicePath, got.MonitorDevicePath) {
		return 3
	}
	if want.TargetID != got.TargetID {
		return 0
	}
	if want.EDIDManufactureID != 0 && got.EDIDManufactureID != 0 {
		if want.EDIDManufactureID == got.EDIDManufactureID && want.EDIDProductCodeID == got.EDIDProductCodeID {
			return 2
		}
		return 0
	}
	if want.MonitorDevicePath != "" && got.MonitorDevicePath != "" {
		return 0
	}
	if want.FriendlyName != "" && strings.EqualFold(want.FriendlyName, got.FriendlyName) {
		return 1
	}
	return 0
}

func samePhysicalMode(want, got TopologyPath) bool {
	w, g := want.Mode, got.Mode
	// CCD may express the same timing with a different denominator. Compare
	// exact rates when saved so 59.94 Hz cannot pass as 60 Hz after rounding.
	if w.RefreshNum != 0 && w.RefreshDen != 0 &&
		(g.RefreshNum == 0 || g.RefreshDen == 0 || uint64(w.RefreshNum)*uint64(g.RefreshDen) != uint64(g.RefreshNum)*uint64(w.RefreshDen)) {
		return false
	}
	return w.Width == g.Width && w.Height == g.Height && (w.RefreshHz == 0 || w.RefreshHz == g.RefreshHz) &&
		w.BitsPerPel == g.BitsPerPel && w.Rotation == g.Rotation &&
		want.IsPrimary == got.IsPrimary && want.PositionX == got.PositionX && want.PositionY == got.PositionY &&
		want.Rotation == got.Rotation && want.Scaling == got.Scaling && want.PixelFormat == got.PixelFormat &&
		(want.Scanline == 0 || want.Scanline == got.Scanline)
}

// Match active paths in saved physical order. PnP can renumber adapters,
// targets and clone groups, so compare identities and clone membership.
func (saved TopologySnapshot) matchPhysical(active TopologySnapshot) ([]TopologyPath, error) {
	n := saved.physicalCount()
	if n == 0 || len(active.Paths) != n || active.physicalCount() != n {
		return nil, errors.New("expected the complete physical topology without virtual outputs")
	}
	matched := make([]TopologyPath, 0, n)
	groups := make(map[int]uint32, n)
	for _, want := range saved.Paths {
		if !want.isLivePhysical() {
			continue
		}
		best, index := 0, -1
		for i, p := range active.Paths {
			rank := physicalRank(want.TargetIdentity, p.TargetIdentity)
			if rank > best {
				best, index = rank, i
			} else if rank == best {
				index = -1
			}
		}
		if _, used := groups[index]; index < 0 || used {
			return nil, errors.New("missing or ambiguous physical display identity")
		}
		got := active.Paths[index]
		if !samePhysicalMode(want, got) {
			return nil, errors.New("physical display mode or layout mismatch")
		}
		for i, group := range groups {
			wasClone := group != 0 && group == want.CloneGroup
			isClone := got.CloneGroup != 0 && got.CloneGroup == active.Paths[i].CloneGroup
			if wasClone != isClone {
				return nil, errors.New("physical display clone group mismatch")
			}
		}
		groups[index] = want.CloneGroup
		matched = append(matched, got)
	}
	return matched, nil
}
