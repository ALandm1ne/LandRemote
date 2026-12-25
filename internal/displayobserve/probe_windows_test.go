//go:build windows

package displayobserve

import (
	"testing"
	"unsafe"
)

func TestCCDLayout(t *testing.T) {
	// Public wingdi.h ABI; sizes and offsets independently checked against the
	// product's Windows SDK headers. These tests need no monitor or console.
	for name, v := range map[string][2]uintptr{
		"source": {unsafe.Sizeof(ccdSource{}), 20}, "target": {unsafe.Sizeof(ccdTarget{}), 48},
		"path": {unsafe.Sizeof(ccdPath{}), 72}, "target offset": {unsafe.Offsetof(ccdPath{}.Target), 20}, "flags offset": {unsafe.Offsetof(ccdPath{}.Flags), 68},
		"mode": {unsafe.Sizeof(ccdMode{}), 64}, "mode union": {unsafe.Offsetof(ccdMode{}.Data), 16},
		"source mode": {unsafe.Sizeof(ccdSourceMode{}), 20}, "source position": {unsafe.Offsetof(ccdSourceMode{}.Left), 12},
		"signal": {unsafe.Sizeof(ccdSignal{}), 48}, "vsync": {unsafe.Offsetof(ccdSignal{}.VSync), 16}, "active size": {unsafe.Offsetof(ccdSignal{}.Active), 24}, "scanline": {unsafe.Offsetof(ccdSignal{}.Scanline), 44},
	} {
		if v[0] != v[1] {
			t.Errorf("%s: %d, expected %d", name, v[0], v[1])
		}
	}
}

func ccdFixture() (ccdPath, []ccdMode) {
	var p ccdPath
	p.Source = ccdSource{Adapter: [2]uint32{2, 1}, ID: 0, Index: 1}
	p.Target = ccdTarget{Adapter: [2]uint32{4, 3}, ID: 6, Index: 0, Refresh: rate{120000, 2000}, Available: 1, Rotation: 1, Scaling: 1}
	p.Flags = pathActive
	rows := []ccdMode{{Kind: 2, ID: 6, Adapter: p.Target.Adapter}, {Kind: 1, ID: 0, Adapter: p.Source.Adapter}}
	*(*ccdSourceMode)(unsafe.Pointer(&rows[1].Data[0])) = ccdSourceMode{size{1920, 1080}, 4, -1920, 20}
	*(*ccdSignal)(unsafe.Pointer(&rows[0].Data[0])) = ccdSignal{PixelRate: 123, VSync: rate{120000, 2002}, Active: size{3840, 2160}, Total: size{4000, 2200}, Scanline: 1}
	return p, rows
}

func TestCCDReadsReportedDesktopAndTargetIndependently(t *testing.T) {
	p, rows := ccdFixture()
	m := readMode(p, rows, onlyActive|virtualAware)
	if m == nil || m.Desktop != (size{1920, 1080}) || m.Target != (size{3840, 2160}) || m.Top != 20 || m.Left != -1920 || m.PathHz != (rate{60, 1}) || m.SignalHz != (rate{60000, 1001}) || m.PixelClock != 123 || m.Boost || m.RefreshAware {
		t.Fatal(m)
	}
	p.Flags |= pathVirtualMode | pathBoostRefresh
	p.Source.Index = (1 << 16) | 0xffff
	p.Target.Index = 0xffff
	m = readMode(p, rows, onlyActive|virtualAware|refreshAware)
	if m == nil || m.Desktop != (size{1920, 1080}) || m.Target != (size{3840, 2160}) || !m.Boost || !m.RefreshAware {
		t.Fatal("packed virtual-mode indices", m)
	}
	p.Target.Refresh = rate{} // unspecified path rate is not a 0 Hz target
	if m := readMode(p, rows, onlyActive|virtualAware|refreshAware); m == nil || m.PathHz != (rate{}) || m.SignalHz.Num == 0 {
		t.Fatal(m)
	}
}

func TestCCDRejectsMissingOrMisidentifiedModes(t *testing.T) {
	for name, change := range map[string]func(*ccdPath, []ccdMode){
		"unavailable target":          func(p *ccdPath, _ []ccdMode) { p.Target.Available = 0 },
		"invalid index":               func(p *ccdPath, _ []ccdMode) { p.Target.Index = 0xffffffff },
		"invalid packed source":       func(p *ccdPath, _ []ccdMode) { p.Flags |= pathVirtualMode; p.Source.Index = 0xffff0000 },
		"wrong mode kind":             func(_ *ccdPath, r []ccdMode) { r[0].Kind = 1 },
		"wrong target":                func(_ *ccdPath, r []ccdMode) { r[0].ID++ },
		"wrong adapter":               func(_ *ccdPath, r []ccdMode) { r[0].Adapter[1]++ },
		"incomplete target frequency": func(_ *ccdPath, r []ccdMode) { (*ccdSignal)(unsafe.Pointer(&r[0].Data[0])).VSync.Den = 0 },
		"malformed path frequency":    func(p *ccdPath, _ []ccdMode) { p.Target.Refresh.Num = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			p, rows := ccdFixture()
			change(&p, rows)
			if m := readMode(p, rows, onlyActive|virtualAware); m != nil {
				t.Fatal(m)
			}
		})
	}
}
