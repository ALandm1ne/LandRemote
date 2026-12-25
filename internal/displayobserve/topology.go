package displayobserve

import (
	"cmp"
	"slices"
	"strings"
)

// Snapshots use the same desktop and signal modes as the version 1 recorder.
type DisplayMode = mode
type DisplaySize = size
type RefreshRate = rate

// TopologySnapshot contains only active paths. Take a fresh snapshot after each
// recovery attempt and compare it with the original pre-session snapshot.
type TopologySnapshot struct {
	Paths []TopologyPath
}

// TopologyPath is an in-memory observation. Device paths and native CCD IDs
// must stay local. Record continues to emit only per-recording aliases.
type TopologyPath struct {
	MonitorDevicePath                    string    `json:"-"`
	EDIDManufactureID, EDIDProductCodeID uint16    `json:"-"`
	SourceAdapter, TargetAdapter         [2]uint32 `json:"-"`
	SourceID, TargetID                   uint32    `json:"-"`
	Technology                           uint32
	IsVirtual, IsPrimary                 bool
	DPIPercent                           uint32 // zero if the source scale is unknown
	Mode                                 DisplayMode
}

type OutputChange struct {
	Before, After TopologyPath
}

type TopologyDiff struct {
	// Complete requires an unambiguous physical baseline and comparable data.
	// Definite differences are still reported when this is false.
	Complete               bool
	Added, Removed         []TopologyPath
	Modified               []OutputChange
	ResidualVirtualOutputs []TopologyPath
}

// IsFullyRestored certifies active physical paths only. A pre-existing virtual
// output invalidates the baseline, and every active post-session virtual output
// is reported, irrespective of ownership. This cannot verify panel wake-up.
func (d TopologyDiff) IsFullyRestored() bool {
	return d.Complete && len(d.Added) == 0 && len(d.Removed) == 0 &&
		len(d.Modified) == 0 && len(d.ResidualVirtualOutputs) == 0
}

// Keep the provider markers in sync with windisplay.isVirtualTarget. CCD's
// virtual-mode and virtual-refresh flags also occur on physical monitors.
func (p TopologyPath) virtual() bool {
	const indirectVirtual = 17
	return p.IsVirtual || p.Technology == indirectVirtual ||
		strings.Contains(strings.ToUpper(p.MonitorDevicePath), "DISPLAY#SMKD1CE#")
}

func (p TopologyPath) comparable() bool {
	m := p.Mode
	return p.IsPrimary == (m.Left == 0 && m.Top == 0) &&
		p.DPIPercent > 0 && m.Desktop.Width > 0 && m.Desktop.Height > 0 &&
		m.Target.Width > 0 && m.Target.Height > 0 && m.SignalHz.Num > 0 && m.SignalHz.Den > 0 &&
		(m.PathHz.Num == 0) == (m.PathHz.Den == 0)
}

func (p TopologyPath) normalized() TopologyPath {
	p.TargetID = 0 // PnP may renumber the target on reconnect.
	p.MonitorDevicePath = strings.ToUpper(p.MonitorDevicePath)
	p.Mode.SignalHz = reduced(p.Mode.SignalHz)
	p.Mode.PathHz = reduced(p.Mode.PathHz)
	return p
}

type topologyIndex struct {
	physical map[string]TopologyPath
	virtual  []TopologyPath
	complete bool
}

func indexTopology(s TopologySnapshot) topologyIndex {
	idx := topologyIndex{physical: make(map[string]TopologyPath), complete: len(s.Paths) > 0}
	seen := make(map[string]bool)
	targets := make(map[endpoint]bool)
	sources := make(map[endpoint]TopologyPath)
	primaryCount := 0
	for _, p := range s.Paths {
		target := endpoint{p.TargetAdapter, p.TargetID}
		if targets[target] || !p.comparable() {
			idx.complete = false
		}
		targets[target] = true
		// Clones can differ in signal timing, but share a single source
		// desktop and DPI. Conflicting readbacks cannot certify recovery.
		source := endpoint{p.SourceAdapter, p.SourceID}
		if other, ok := sources[source]; ok {
			if other.Mode.Desktop != p.Mode.Desktop || other.Mode.Left != p.Mode.Left ||
				other.Mode.Top != p.Mode.Top || other.Mode.PixelFormat != p.Mode.PixelFormat ||
				other.DPIPercent != p.DPIPercent {
				idx.complete = false
			}
		} else {
			sources[source] = p
			if p.IsPrimary {
				primaryCount++
			}
		}
		if p.virtual() {
			idx.virtual = append(idx.virtual, p)
			continue
		}
		// Manufacturer and product identify a model, not a specific monitor.
		// Never pair ambiguous targets by enumeration order or a reused ID.
		key := strings.ToUpper(p.MonitorDevicePath)
		if strings.TrimSpace(key) == "" || seen[key] {
			idx.complete = false
			delete(idx.physical, key)
			continue
		}
		seen[key] = true
		idx.physical[key] = p
	}
	if primaryCount != 1 {
		idx.complete = false
	}
	return idx
}

// DiffTopologies compares active physical paths by case-insensitive device
// path. EDID data, source routing, connector, primary role, DPI and the entire
// mode (including exact rational rates) must agree. Inputs remain untouched.
func DiffTopologies(before, after TopologySnapshot) TopologyDiff {
	a, b := indexTopology(before), indexTopology(after)
	d := TopologyDiff{
		Complete:               a.complete && b.complete && len(a.virtual) == 0,
		ResidualVirtualOutputs: b.virtual,
	}
	for key, old := range a.physical {
		current, ok := b.physical[key]
		if !ok {
			d.Removed = append(d.Removed, old)
		} else if old.normalized() != current.normalized() {
			d.Modified = append(d.Modified, OutputChange{old, current})
		}
	}
	for key, current := range b.physical {
		if _, ok := a.physical[key]; !ok {
			d.Added = append(d.Added, current)
		}
	}
	slices.SortFunc(d.Added, comparePaths)
	slices.SortFunc(d.Removed, comparePaths)
	slices.SortFunc(d.Modified, func(a, b OutputChange) int { return comparePaths(a.Before, b.Before) })
	slices.SortFunc(d.ResidualVirtualOutputs, comparePaths)
	return d
}

func comparePaths(a, b TopologyPath) int {
	return cmp.Or(
		strings.Compare(strings.ToUpper(a.MonitorDevicePath), strings.ToUpper(b.MonitorDevicePath)),
		cmp.Compare(a.TargetAdapter[0], b.TargetAdapter[0]),
		cmp.Compare(a.TargetAdapter[1], b.TargetAdapter[1]),
		cmp.Compare(a.TargetID, b.TargetID),
	)
}
