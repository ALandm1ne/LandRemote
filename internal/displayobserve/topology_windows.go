//go:build windows

package displayobserve

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DisplayConfigGetDeviceInfo uses a four-byte-aligned LUID, like the CCD
// structures in probe_windows.go. The DPI request mirrors windisplay.readDPI.
type deviceHeader struct {
	Kind    int32
	Size    uint32
	Adapter [2]uint32
	ID      uint32
}

type targetName struct {
	Header                deviceHeader
	Flags, Technology     uint32
	Manufacturer, Product uint16
	Connector             uint32
	Friendly              [64]uint16
	Path                  [128]uint16
}

type sourceDPI struct {
	Header                 deviceHeader
	MinRel, CurRel, MaxRel int32
}

var getDeviceInfo = user32.NewProc("DisplayConfigGetDeviceInfo")

func (d sourceDPI) percent() uint32 {
	// The offsets are relative to the recommended setting. Do not clamp
	// malformed or unsupported readback into an apparent restoration.
	steps := [...]uint32{100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500}
	if d.MinRel > 0 || d.MaxRel < 0 || d.CurRel < d.MinRel || d.CurRel > d.MaxRel ||
		int64(d.MaxRel)-int64(d.MinRel) >= int64(len(steps)) {
		return 0
	}
	return steps[d.CurRel-d.MinRel]
}

func readMetadata(p rawPath) (targetName, uint32) {
	var name targetName
	name.Header = deviceHeader{2, uint32(unsafe.Sizeof(name)), p.target.adapter, p.target.id}
	if rc, _, _ := getDeviceInfo.Call(uintptr(unsafe.Pointer(&name))); rc != 0 {
		name = targetName{}
	}
	var dpi sourceDPI
	dpi.Header = deviceHeader{-3, uint32(unsafe.Sizeof(dpi)), p.source.adapter, p.source.id}
	if rc, _, _ := getDeviceInfo.Call(uintptr(unsafe.Pointer(&dpi))); rc != 0 {
		return name, 0
	}
	return name, dpi.percent()
}

// CaptureTopology reads the current interactive desktop without changing
// display state. A missing identity, mode or DPI remains unknown so callers
// can still see virtual leaks while DiffTopologies refuses to certify recovery.
func CaptureTopology() (TopologySnapshot, error) {
	return captureTopology(activePaths, readMetadata)
}

func captureTopology(query func() ([]rawPath, error), metadata func(rawPath) (targetName, uint32)) (TopologySnapshot, error) {
	rows, err := query()
	if err != nil {
		return TopologySnapshot{}, err
	}
	// Bracket the per-path metadata reads with active queries. A reconnect
	// during the reads can otherwise attach one monitor's identity to another.
	guard := observer{sources: aliases{}, targets: aliases{}}
	first := guard.observe(rows, nil)
	var s TopologySnapshot
	for _, p := range rows {
		name, dpi := metadata(p)
		path := TopologyPath{
			MonitorDevicePath: windows.UTF16ToString(name.Path[:]),
			SourceAdapter:     p.source.adapter, SourceID: p.source.id,
			TargetAdapter: p.target.adapter, TargetID: p.target.id,
			Technology: p.technology, DPIPercent: dpi,
		}
		if name.Flags&4 != 0 { // edidIdsValid
			path.EDIDManufactureID, path.EDIDProductCodeID = name.Manufacturer, name.Product
		}
		if p.mode != nil {
			path.Mode = *p.mode
			path.IsPrimary = p.mode.Left == 0 && p.mode.Top == 0
		}
		path.IsVirtual = path.virtual()
		s.Paths = append(s.Paths, path)
	}
	if first.Complete {
		check, err := query()
		if err != nil {
			return TopologySnapshot{}, err
		}
		if guard.observe(check, nil).State != "matches-baseline" {
			return TopologySnapshot{}, errors.New("active display paths changed during topology capture")
		}
	}
	return s, nil
}
