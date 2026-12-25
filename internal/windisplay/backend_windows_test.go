package windisplay

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsABI(t *testing.T) {
	var p displayPath
	var m displayMode
	var tn targetName
	var sn sourceName
	var get dpiGet
	var set dpiSet
	var d devMode
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"path size", unsafe.Sizeof(p), 72}, {"path target", unsafe.Offsetof(p.Target), 20}, {"path flags", unsafe.Offsetof(p.Flags), 68},
		{"target refresh", unsafe.Offsetof(p.Target.Refresh), 28}, {"source index", unsafe.Offsetof(p.Source.Index), 12},
		{"mode size", unsafe.Sizeof(m), 64}, {"mode adapter", unsafe.Offsetof(m.Adapter), 8}, {"mode union", unsafe.Offsetof(m.Data), 16},
		{"device header", unsafe.Sizeof(tn.Header), 20}, {"header ID", unsafe.Offsetof(tn.Header.ID), 16},
		{"adapter name size", unsafe.Sizeof(adapterName{}), 276},
		{"DXGI dedicated VRAM", unsafe.Offsetof(dxgiDesc1{}.DedicatedVideoMemory), 272},
		{"DXGI adapter LUID", unsafe.Offsetof(dxgiDesc1{}.LUID), 272 + 3*unsafe.Sizeof(uintptr(0))},
		{"target name size", unsafe.Sizeof(tn), 420}, {"target flags", unsafe.Offsetof(tn.Flags), 20}, {"EDID manufacturer", unsafe.Offsetof(tn.Manufacturer), 28},
		{"friendly name", unsafe.Offsetof(tn.Friendly), 36}, {"monitor path", unsafe.Offsetof(tn.Path), 164},
		{"source name size", unsafe.Sizeof(sn), 84}, {"GDI name", unsafe.Offsetof(sn.GDI), 20},
		{"get DPI size", unsafe.Sizeof(get), 32}, {"minimum", unsafe.Offsetof(get.MinRel), 20}, {"current", unsafe.Offsetof(get.CurRel), 24}, {"maximum", unsafe.Offsetof(get.MaxRel), 28},
		{"set DPI size", unsafe.Sizeof(set), 24}, {"set scale", unsafe.Offsetof(set.ScaleRel), 20},
		{"DEVMODEW size", unsafe.Sizeof(d), 220}, {"dmSize", unsafe.Offsetof(d.Size), 68}, {"dmFields", unsafe.Offsetof(d.Fields), 72},
		{"dmPosition", unsafe.Offsetof(d.X), 76}, {"dmDisplayOrientation", unsafe.Offsetof(d.Orientation), 84}, {"dmBitsPerPel", unsafe.Offsetof(d.BitsPerPel), 168},
		{"dmPelsWidth", unsafe.Offsetof(d.Width), 172}, {"dmPelsHeight", unsafe.Offsetof(d.Height), 176}, {"dmDisplayFrequency", unsafe.Offsetof(d.Frequency), 184},
		{"DISPLAY_DEVICEW size", unsafe.Sizeof(displayDevice{}), 840},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

func TestLiveQueryPrimary(t *testing.T) {
	s, err := QueryPrimary()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, ErrTargetNotFound) {
		t.Skipf("interactive display unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("current %dx%d @ %d Hz, resolutions %+v, DPI %+v", s.CurrentMode.Width, s.CurrentMode.Height, s.CurrentMode.RefreshHz, s.Resolutions, s.DPI)
	if len(s.SupportedModes) == 0 || s.Target.GdiDeviceName == "" {
		t.Fatal("missing monitor modes or GDI name")
	}
	for _, o := range s.Resolutions {
		if !slices.IsSorted(o.RefreshRatesHz) || len(o.RefreshRatesHz) == 0 {
			t.Fatalf("invalid refresh list %+v", o)
		}
	}
}

func TestMatchRank(t *testing.T) {
	id := TargetIdentity{MonitorDevicePath: "path1", GdiDeviceName: "gdi1", TargetID: 1, EDIDManufactureID: 2, EDIDProductCodeID: 3}
	other := id
	other.TargetID = 4
	if matchRank(&id, other, false) != 3 {
		t.Fatal("lost stable monitor path")
	}
	other = id
	other.MonitorDevicePath = "path2"
	if matchRank(&id, other, false) != 2 {
		t.Fatal("lost EDID fallback")
	}
	other.EDIDProductCodeID++
	if matchRank(&id, other, true) != 0 {
		t.Fatal("matched a replacement monitor")
	}
	other = TargetIdentity{GdiDeviceName: "GDI1"}
	if matchRank(&id, other, true) != 1 || matchRank(&id, other, false) != 0 {
		t.Fatal("incorrect primary GDI fallback")
	}
}

func TestTemporaryCCDConfiguration(t *testing.T) {
	for _, failValidation := range []bool{false, true} {
		paths := []displayPath{
			{Source: pathSource{ID: 4, Index: 0}, Target: pathTarget{Index: 1, Rotation: 1, Scaling: 3}},
			{Source: pathSource{ID: 5, Index: 2}, Target: pathTarget{Index: 3}},
		}
		modes := []displayMode{{Kind: 1, ID: 4}, {Kind: 2}, {Kind: 1, ID: 5}, {Kind: 2}}
		mon := monitor{topology: topology{paths, modes}}
		src := mon.source(paths[0].Source)
		*src = sourceMode{1920, 1080, 4, -200, 30}
		otherPath, otherModes := paths[1], slices.Clone(modes[1:])
		desired := mode(1280, 720, 60)
		desired.RefreshNum, desired.RefreshDen = 60000, 1001
		var flags []uintptr
		err := mon.configure(desired, func(got topology, flag uintptr) error {
			flags = append(flags, flag)
			p := got.paths[0]
			if *got.source(p.Source) != (sourceMode{1280, 720, 4, -200, 30}) || p.Target.Index != 0xffffffff ||
				p.Target.Refresh != (rational{60000, 1001}) || p.Target.Rotation != 1 || p.Target.Scaling != 3 {
				t.Fatal("unexpected supplied source or target", p)
			}
			if got.paths[1] != otherPath || !slices.Equal(got.modes[1:], otherModes) {
				t.Fatal("another path or mode changed")
			}
			if failValidation {
				return windows.ERROR_INVALID_PARAMETER
			}
			return nil
		})
		want := []uintptr{0x460, 0x4a0} // VALIDATE then APPLY, neither persists the configuration.
		if failValidation {
			want = want[:1]
		}
		if (err != nil) != failValidation || !slices.Equal(flags, want) {
			t.Fatal(flags, err)
		}
	}
}

func liveAlternate(s Snapshot) (ApplyRequest, bool) {
	cur := s.CurrentMode
	// Prefer the closest smaller resolution at desktop refresh.
	var best Mode
	var bestDelta uint64 = ^uint64(0)
	area := uint64(cur.Width) * uint64(cur.Height)
	for _, m := range s.SupportedModes {
		if m.Width == cur.Width && m.Height == cur.Height {
			continue
		}
		a := uint64(m.Width) * uint64(m.Height)
		delta := max(a, area) - min(a, area)
		if delta < bestDelta || (delta == bestDelta && m.Width <= cur.Width) {
			best, bestDelta = m, delta
		}
	}
	if best.Width != 0 {
		return ApplyRequest{Width: best.Width, Height: best.Height, DPIRecommended: s.DPI.Supported}, true
	}
	for _, m := range s.SupportedModes {
		if m.RefreshHz != cur.RefreshHz {
			return ApplyRequest{RefreshHz: m.RefreshHz}, true
		}
	}
	for _, p := range s.DPI.AvailablePercents {
		if p != s.DPI.CurrentPercent {
			return ApplyRequest{DPIPercent: p}, true
		}
	}
	return ApplyRequest{}, false
}

func TestLiveRoundTripAndJournalRecovery(t *testing.T) {
	if os.Getenv("LANDREMOTE_LIVE_DISPLAY_TEST") != "1" {
		t.Skip("set LANDREMOTE_LIVE_DISPLAY_TEST=1 to mutate the console display")
	}
	// A fixed path survives process termination or a failed cleanup.
	path := filepath.Join(os.TempDir(), "LandRemote-live-display-test", JournalFilename)
	t.Logf("recovery journal: %s", path)
	manager := NewManager(path)
	if _, err := manager.Restore(); err != nil {
		t.Fatalf("recover previous run: %v", err)
	}
	orig, err := manager.Query()
	if err != nil {
		t.Fatal(err)
	}
	req, ok := liveAlternate(orig)
	if !ok {
		t.Skip("monitor has no alternate setting")
	}
	expected, _, err := ResolveMode(orig, req.Width, req.Height, req.RefreshHz)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := NewManager(path).Restore(); err != nil {
			t.Errorf("safety restore: %v (journal %s)", err, path)
		}
	}()
	result, err := manager.Apply(req)
	if err != nil || result.DegradedReason != "" {
		t.Fatalf("apply: %v (%s, %s)", err, result.DegradedReason, result.AppliedDPI.Error)
	}
	got, err := manager.Query()
	if err != nil {
		t.Fatal(err)
	}
	if !sameMode(got.CurrentMode, expected) || (req.DPIPercent != 0 && got.DPI.CurrentPercent != req.DPIPercent) ||
		(req.DPIRecommended && (!got.DPI.Supported || got.DPI.CurrentPercent != got.DPI.RecommendedPercent)) {
		t.Fatal("alternate setting failed independent readback")
	}
	reopened := NewManager(path)
	r, err := reopened.Restore()
	if err != nil || !r.HadPending || !r.Restored {
		t.Fatalf("recovery: %+v, %v", r, err)
	}
	got, err = reopened.Query()
	if err != nil || !sameMode(got.CurrentMode, orig.CurrentMode) || (orig.DPI.Supported && (!got.DPI.Supported || got.DPI.CurrentPercent != orig.DPI.CurrentPercent)) {
		t.Fatalf("baseline readback: %+v, %v", got.CurrentMode, err)
	}
	if pending, err := reopened.HasPendingRestore(); err != nil || pending {
		t.Fatalf("pending after restore: %t, %v", pending, err)
	}
}
