package displayobserve

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func physicalPath(name string, id uint32) TopologyPath {
	return TopologyPath{
		MonitorDevicePath: name, EDIDManufactureID: 12345, EDIDProductCodeID: 6789,
		TargetAdapter: [2]uint32{11, 12}, TargetID: id, SourceAdapter: [2]uint32{11, 12}, SourceID: id,
		Technology: 10, IsPrimary: id == 1, DPIPercent: 125,
		Mode: DisplayMode{
			Desktop: DisplaySize{1920, 1080}, Target: DisplaySize{3840, 2160},
			Left: int32(id-1) * 1920, Rotation: 1, Scaling: 1, PixelFormat: 4,
			SignalHz: RefreshRate{60000, 1001}, PathHz: RefreshRate{60, 1},
			RefreshAware: true, // also possible on real physical panels
		},
	}
}

func topology(paths ...TopologyPath) TopologySnapshot {
	return TopologySnapshot{Paths: paths}
}

func TestSingleMonitorRestoration(t *testing.T) {
	a := physicalPath("Monitor-A", 1)
	b := a
	b.MonitorDevicePath = "MONITOR-a"
	b.TargetID = 0
	b.Mode.SignalHz = RefreshRate{120000, 2002}
	b.Mode.PathHz = RefreshRate{60000, 1000}
	for _, after := range []TopologyPath{a, b} {
		if d := DiffTopologies(topology(a), topology(after)); !d.IsFullyRestored() {
			t.Fatalf("same display, equivalent rates: %+v", d)
		}
	}
}

func TestPortraitAndPrimaryRecovery(t *testing.T) {
	main, left := physicalPath("main", 1), physicalPath("left", 2)
	left.Mode.Desktop = DisplaySize{1080, 1920}
	left.Mode.Left, left.Mode.Top, left.Mode.Rotation = -1080, -240, 2
	base := topology(main, left)
	// Same-model monitors can exchange target IDs without changing paths.
	reconnected := topology(left, main)
	reconnected.Paths[0].TargetID, reconnected.Paths[1].TargetID = 1, 2
	if d := DiffTopologies(base, reconnected); !d.IsFullyRestored() {
		t.Fatalf("reordered paths: %+v", d)
	}
	a, b := main, left
	a.IsPrimary, b.IsPrimary = false, true
	a.Mode.Left, a.Mode.Top, b.Mode.Left, b.Mode.Top = 1080, 240, 0, 0
	d := DiffTopologies(base, topology(a, b))
	want := []OutputChange{{left, b}, {main, a}}
	if d.IsFullyRestored() || !d.Complete || !slices.Equal(d.Modified, want) {
		t.Fatalf("primary switched: %+v", d)
	}
	if !slices.Equal(base.Paths, []TopologyPath{main, left}) || !DiffTopologies(base, reconnected).IsFullyRestored() {
		t.Fatal("the same baseline must survive repeated reconnects")
	}
}

func TestPhysicalDrift(t *testing.T) {
	old := physicalPath("monitor", 1)
	for name, mutate := range map[string]func(*TopologyPath){
		"source route":      func(p *TopologyPath) { p.SourceID++ },
		"source adapter":    func(p *TopologyPath) { p.SourceAdapter[1]++ },
		"target adapter":    func(p *TopologyPath) { p.TargetAdapter[0]++ },
		"connector":         func(p *TopologyPath) { p.Technology++ },
		"EDID changed":      func(p *TopologyPath) { p.EDIDProductCodeID++ },
		"primary flag":      func(p *TopologyPath) { p.IsPrimary = false },
		"DPI":               func(p *TopologyPath) { p.DPIPercent = 150 },
		"desktop":           func(p *TopologyPath) { p.Mode.Desktop.Width++ },
		"signal":            func(p *TopologyPath) { p.Mode.Target.Height++ },
		"signal refresh":    func(p *TopologyPath) { p.Mode.SignalHz = RefreshRate{60, 1} },
		"path refresh":      func(p *TopologyPath) { p.Mode.PathHz = RefreshRate{60000, 1001} },
		"unspecified rate":  func(p *TopologyPath) { p.Mode.PathHz = RefreshRate{} },
		"negative x":        func(p *TopologyPath) { p.Mode.Left-- },
		"vertical position": func(p *TopologyPath) { p.Mode.Top++ },
		"rotation":          func(p *TopologyPath) { p.Mode.Rotation++ },
		"scaling":           func(p *TopologyPath) { p.Mode.Scaling++ },
		"boost":             func(p *TopologyPath) { p.Mode.Boost = true },
	} {
		t.Run(name, func(t *testing.T) {
			p := old
			mutate(&p)
			d := DiffTopologies(topology(old), topology(p))
			if d.IsFullyRestored() || len(d.Added)+len(d.Removed)+len(d.ResidualVirtualOutputs) != 0 ||
				!slices.Equal(d.Modified, []OutputChange{{old, p}}) {
				t.Fatalf("missed change: %+v", d)
			}
		})
	}
}

func TestDiffOrderingAndIdentity(t *testing.T) {
	main := physicalPath("primary", 1)
	oldA, oldB := physicalPath("old-a", 2), physicalPath("old-b", 3)
	// A different monitor path with the same EDID model and reused target
	// number is a replacement.
	newA, newB := physicalPath("new-a", 2), physicalPath("new-b", 3)
	vA, vB := physicalPath("explicit", 4), physicalPath("indirect", 5)
	vA.IsVirtual, vB.Technology = true, 17
	before, after := topology(main, oldB, oldA), topology(vB, newB, newA, main, vA)
	want := TopologyDiff{Complete: true, Added: []TopologyPath{newA, newB}, Removed: []TopologyPath{oldA, oldB},
		ResidualVirtualOutputs: []TopologyPath{vA, vB}}
	for range 10 {
		if got := DiffTopologies(before, after); !reflect.DeepEqual(got, want) || got.IsFullyRestored() {
			t.Fatalf("unexpected diff: %+v", got)
		}
		slices.Reverse(before.Paths)
		slices.Reverse(after.Paths)
	}
	if DiffTopologies(topology(main), topology(main, oldA)).IsFullyRestored() ||
		DiffTopologies(topology(main, oldA), topology(main)).IsFullyRestored() {
		t.Fatal("adding or removing a physical monitor alone must prevent restoration")
	}
}

func TestResidualVirtualOutputs(t *testing.T) {
	main := physicalPath("primary", 1)
	v := physicalPath(`\\?\display#smkd1ce#test`, 2)
	for _, snapshot := range []TopologySnapshot{topology(main, v), topology(v)} {
		d := DiffTopologies(topology(main), snapshot)
		if d.IsFullyRestored() || !slices.Equal(d.ResidualVirtualOutputs, []TopologyPath{v}) || len(d.Added) > 0 {
			t.Fatalf("missed Super Screen: %+v", d)
		}
		if DiffTopologies(snapshot, topology(main)).IsFullyRestored() || DiffTopologies(snapshot, snapshot).IsFullyRestored() {
			t.Fatal("a virtual baseline cannot certify physical recovery")
		}
	}
	v.Mode = DisplayMode{}
	d := DiffTopologies(topology(main), topology(main, v))
	if d.Complete || d.IsFullyRestored() || !slices.Equal(d.ResidualVirtualOutputs, []TopologyPath{v}) {
		t.Fatal("lost virtual output during incomplete probe", d)
	}
}

func TestIncompleteTopologyIsNotEvidence(t *testing.T) {
	a := physicalPath("panel", 1)
	if (TopologyDiff{}).IsFullyRestored() {
		t.Fatal("zero-value diff")
	}
	for name, mutate := range map[string]func(*TopologyPath){
		"unknown path":      func(p *TopologyPath) { p.MonitorDevicePath = "" },
		"unknown DPI":       func(p *TopologyPath) { p.DPIPercent = 0 },
		"missing mode":      func(p *TopologyPath) { p.Mode = DisplayMode{} },
		"missing rate":      func(p *TopologyPath) { p.Mode.SignalHz.Den = 0 },
		"partial rate":      func(p *TopologyPath) { p.Mode.PathHz.Num = 0 },
		"absent primary":    func(p *TopologyPath) { p.IsPrimary = false },
		"misplaced primary": func(p *TopologyPath) { p.Mode.Top = 1 },
	} {
		p := a
		mutate(&p)
		if d := DiffTopologies(topology(p), topology(p)); d.Complete || d.IsFullyRestored() {
			t.Errorf("accepted %s", name)
		}
	}
	duplicate := physicalPath("PANEL", 2)
	reused := physicalPath("other", 2)
	reused.TargetID = a.TargetID
	for _, s := range []TopologySnapshot{topology(), topology(a, duplicate), topology(reused, a), topology(a, a)} {
		if d := DiffTopologies(s, s); d.Complete || d.IsFullyRestored() {
			t.Errorf("accepted ambiguous observation: %+v", d)
		}
	}
}

func TestCloneIdentityAndPrivacy(t *testing.T) {
	a := physicalPath("monitor-local-id", 1)
	b := a
	b.MonitorDevicePath, b.TargetID = "clone-local-id", 72539
	base := topology(a, b)
	if !DiffTopologies(base, base).IsFullyRestored() {
		t.Fatal("two clones may share the same primary source")
	}
	badClone := b
	badClone.DPIPercent = 175
	inconsistent := topology(a, badClone)
	if DiffTopologies(inconsistent, inconsistent).IsFullyRestored() {
		t.Fatal("contradictory source DPI must fail even on identical reads")
	}
	b.SourceID++
	d := DiffTopologies(base, topology(a, b))
	if d.Complete || d.IsFullyRestored() || len(d.Modified) != 1 {
		t.Fatal("distinct primary sources must fail", d)
	}
	buf, err := json.Marshal(d)
	if err != nil || strings.Contains(string(buf), "local-id") || strings.Contains(string(buf), "72539") ||
		strings.Contains(string(buf), "12345") {
		t.Fatal("leaked raw monitor identity", err, string(buf))
	}
}
