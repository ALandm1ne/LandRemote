//go:build windows

package displayobserve

import (
	"errors"
	"math"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestDeviceMetadataLayout(t *testing.T) {
	if unsafe.Sizeof(deviceHeader{}) != 20 || unsafe.Sizeof(targetName{}) != 420 ||
		unsafe.Offsetof(targetName{}.Path) != 164 || unsafe.Sizeof(sourceDPI{}) != 32 {
		t.Fatal("CCD device info layout changed")
	}
}

func TestDPIScaleReadback(t *testing.T) {
	for _, tc := range []struct {
		min, cur, max int32
		want          uint32
	}{
		{-2, 0, 7, 150}, {-1, -1, 1, 100}, {-2, 5, 9, 300}, {-2, 6, 9, 350},
		{-1, -2, 3, 0}, {-1, 4, 3, 0}, {1, 1, 3, 0}, {-2, -1, -1, 0},
		{math.MinInt32, 0, math.MaxInt32, 0},
	} {
		d := sourceDPI{MinRel: tc.min, CurRel: tc.cur, MaxRel: tc.max}
		if got := d.percent(); got != tc.want {
			t.Errorf("%+v: got %d%%", tc, got)
		}
	}
}

func TestCaptureTopologyFromSyntheticCCD(t *testing.T) {
	main, left := samplePath(11, 1), samplePath(11, 2)
	left.source.id, left.mode.Left, left.mode.Top = 1, -1920, -250
	calls := 0
	query := func() ([]rawPath, error) {
		calls++
		if calls == 1 {
			return []rawPath{main, left}, nil
		}
		return []rawPath{left, main}, nil
	}
	metadata := func(p rawPath) (targetName, uint32) {
		name := targetName{Manufacturer: 10, Product: 20}
		device, dpi := "left", uint32(150)
		if p.target == main.target {
			device, dpi, name.Flags = "main", 125, 4
		}
		path, _ := windows.UTF16FromString(device)
		copy(name.Path[:], path)
		return name, dpi
	}
	s, err := captureTopology(query, metadata)
	if err != nil || calls != 2 || len(s.Paths) != 2 || !DiffTopologies(s, s).IsFullyRestored() {
		t.Fatal(s, calls, err)
	}
	a, b := s.Paths[0], s.Paths[1]
	if a.MonitorDevicePath != "main" || a.EDIDManufactureID != 10 || a.EDIDProductCodeID != 20 ||
		a.DPIPercent != 125 || !a.IsPrimary || b.IsPrimary || b.EDIDManufactureID != 0 ||
		b.DPIPercent != 150 || b.SourceID != 1 || b.TargetID != 2 || b.Mode.Left != -1920 {
		t.Fatal("incorrect active path metadata", s)
	}
	main.mode.Desktop.Width = 1280
	if s.Paths[0].Mode.Desktop.Width != 1920 {
		t.Fatal("snapshot retained driver scratch storage")
	}
}

func TestCaptureTopologyRejectsTornObservation(t *testing.T) {
	fail := errors.New("no console")
	for _, fault := range []string{"first", "second", "mode changed"} {
		calls := 0
		query := func() ([]rawPath, error) {
			calls++
			if (calls == 1 && fault == "first") || (calls == 2 && fault == "second") {
				return nil, fail
			}
			p := samplePath(5, 1)
			if calls > 1 {
				p.mode.Desktop.Width++
			}
			return []rawPath{p}, nil
		}
		s, err := captureTopology(query, func(rawPath) (targetName, uint32) { return targetName{}, 0 })
		if err == nil || len(s.Paths) > 0 || (fault != "mode changed" && !errors.Is(err, fail)) {
			t.Fatal("unexpected successful capture", fault, s, err)
		}
	}
}

func TestCapturePartialVirtualOutput(t *testing.T) {
	p := samplePath(7, 2)
	p.mode, p.technology = nil, 17
	s, err := captureTopology(func() ([]rawPath, error) { return []rawPath{p}, nil },
		func(rawPath) (targetName, uint32) { return targetName{}, 0 })
	d := DiffTopologies(topology(physicalPath("main", 1)), s)
	if err != nil || d.Complete || len(d.ResidualVirtualOutputs) != 1 || !d.ResidualVirtualOutputs[0].IsVirtual {
		t.Fatal("lost residual without monitor metadata", err, d)
	}
}
