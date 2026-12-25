package windisplay

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"
)

func TestIsVirtualTarget(t *testing.T) {
	id := TargetIdentity{MonitorDevicePath: `\\?\DISPLAY#DELD0E6#1`}
	if !isVirtualTarget(5, id, `\\?\rOoT#DiSpLaY#0000`) || isSudoVDA(id) || isVirtualTarget(5, id, `\\?\PCI#VEN_10DE`) {
		t.Fatal("spoofed HDMI classification must follow adapter identity")
	}
	for _, tc := range []struct {
		tech    uint32
		path    string
		virtual bool
	}{
		{17, "", true},
		{5, `\\?\DISPLAY#SMKD1CE#1&15ecd195&0&UID263#{e6f07b5f-ee97-4a90-b076-33f57bf4eaa7}`, true},
		{5, `\\?\display#smkd1ce#1`, true},
		{10, `\\?\DISPLAY#DEL41C0#1`, false},
	} {
		if got := isVirtualTarget(tc.tech, TargetIdentity{MonitorDevicePath: tc.path}, ""); got != tc.virtual {
			t.Errorf("isVirtualTarget(%d, %q) = %t, want %t", tc.tech, tc.path, got, tc.virtual)
		}
	}
}

func TestSudoVDAIdentity(t *testing.T) {
	edid := departedSudoVDA().TargetIdentity
	if !isSudoVDA(TargetIdentity{MonitorDevicePath: "display#smkd1ce#1"}) ||
		!isSudoVDA(edid) || !isVirtualTarget(5, edid, "") {
		t.Fatal("missed SudoVDA device path or retained EDID")
	}
	if isSudoVDA(TargetIdentity{EDIDManufactureID: 0xAB4D}) || isSudoVDA(TargetIdentity{EDIDProductCodeID: 0xD1CE}) {
		t.Fatal("partial EDID identified a SudoVDA display")
	}
}

func TestVirtualMatchRequiresKnownPath(t *testing.T) {
	v := VirtualTarget{AdapterLUID: AdapterLUID{1, 0}, TargetID: 3, MonitorDevicePath: "Monitor-A"}
	if virtualMatch(v, v.AdapterLUID, v.TargetID, "") || virtualMatch(v, v.AdapterLUID, v.TargetID, "other") ||
		!virtualMatch(v, v.AdapterLUID, 4, "monitor-a") {
		t.Fatal("known device path must take precedence over the CCD endpoint")
	}
	v.MonitorDevicePath = ""
	if !virtualMatch(v, v.AdapterLUID, v.TargetID, "") || virtualMatch(v, v.AdapterLUID, 4, "") ||
		virtualMatch(v, AdapterLUID{2, 0}, v.TargetID, "") {
		t.Fatal("unknown device path must match both adapter and target")
	}
}

func TestTopologyGhost(t *testing.T) {
	ghost := departedSudoVDA()
	rec := SuperScreenJournalRecord{Headless: true, VirtualTarget: VirtualTarget{AdapterLUID: ghost.AdapterLUID, TargetID: ghost.TargetID}}
	for _, tc := range []struct {
		name          string
		virtual, sudo bool
		status        uint32
		path          string
		departed      bool
	}{
		{"system forced", true, true, 0x11, "retained", true},
		{"missing device path", true, true, 1, "", true},
		{"forced third party", true, false, 0x11, "GameViewer", true},
		{"live SudoVDA", true, true, 1, "DISPLAY#SMKD1CE#1", false},
		{"boot and path forced", true, true, 0x0d, "DISPLAY#SMKD1CE#1", false},
		{"third party", true, false, 1, "GameViewer", false},
		{"unidentified virtual", true, false, 1, "", false},
		{"forced HDMI", false, false, 0x11, "", true},
		{"forced with identity", false, false, 0x1d, "retained", true},
		{"unidentified physical", false, false, 1, "", false},
		{"physical", false, false, 1, "monitor", false},
	} {
		p := TopologyPath{AdapterLUID: ghost.AdapterLUID, TargetID: ghost.TargetID, TargetStatus: tc.status,
			IsVirtual: tc.virtual, IsSudoVDA: tc.sudo, TargetIdentity: TargetIdentity{MonitorDevicePath: tc.path}}
		s := TopologySnapshot{Paths: []TopologyPath{p}}
		if p.isGhost() != tc.departed || (s.liveOutputCount() == 0) != tc.departed ||
			(rec.sessionTarget(s) == nil) != tc.departed {
			t.Errorf("%s: incorrect ghost classification or endpoint match", tc.name)
		}
	}
}

func TestRestoreHeadlessRoutes(t *testing.T) {
	for _, name := range []string{"no paths", "third party", "forced third party", "missing", "physical", "already active", "SudoVDA"} {
		t.Run(name, func(t *testing.T) {
			target := TargetIdentity{MonitorDevicePath: "third-party"}
			saved := TopologySnapshot{Paths: []TopologyPath{{IsVirtual: true, TargetIdentity: target, IsSudoVDA: name == "SudoVDA"}}}
			if name == "forced third party" {
				saved.Paths[0].TargetStatus = 0x11
			}
			if name == "no paths" {
				saved.Paths = nil
			}
			if name == "missing" {
				target.MonitorDevicePath = "another target"
			}
			route := monitor{id: target, topology: topology{paths: []displayPath{{Target: pathTarget{ID: 23}}}}}
			var applies, sets int
			query := func() (TopologySnapshot, error) {
				if sets > 0 || name == "already active" {
					return TopologySnapshot{Paths: []TopologyPath{{}}}, nil
				}
				return TopologySnapshot{}, nil
			}
			db, err := restoreHeadless(saved, query, func() ([]monitor, []monitor, error) {
				if name == "physical" {
					return []monitor{route}, nil, nil
				}
				return nil, []monitor{route}, nil
			}, func(cfg topology) error {
				applies++
				if len(cfg.paths) != 1 || cfg.paths[0].Target.ID != 23 {
					t.Fatal(cfg)
				}
				return errors.New("other driver disappeared")
			}, func(...uintptr) (uintptr, uintptr, error) { sets++; return 0, 0, nil })
			if err != nil || db != (name == "physical") || (sets == 1) != db || (applies == 1) != (name == "third party") {
				t.Fatal(db, err, applies, sets)
			}
		})
	}
}

func TestRestoreHeadlessSkipsForcedRoutes(t *testing.T) {
	raw := topology{paths: []displayPath{
		{Target: pathTarget{Technology: 5, Available: 1, Status: 0x11}},
		{Target: pathTarget{Technology: outputTechIndirectVirtual, Available: 1, Status: 0x1d}},
	}}
	saved := TopologySnapshot{Paths: []TopologyPath{forcedHDMI()}}
	queried := false
	db, err := restoreHeadless(saved, func() (TopologySnapshot, error) {
		return saved, nil
	}, func() ([]monitor, []monitor, error) {
		queried = true
		physical, other, err := raw.availableRoutes()
		if len(physical) != 0 || len(other) != 0 || err != nil {
			t.Fatal("forced route survived enumeration", physical, other, err)
		}
		return physical, other, err
	}, func(topology) error {
		t.Fatal("unexpected topology replay")
		return nil
	}, func(...uintptr) (uintptr, uintptr, error) {
		t.Fatal("unexpected DATABASE_CURRENT")
		return 0, 0, nil
	})
	if err != nil || db || !queried {
		t.Fatal(db, err, queried)
	}
}

func TestSuperScreenScanline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        Mode
		saved, want uint32
	}{
		{"default progressive", Mode{RefreshHz: 60}, 0, 1},
		{"preserve interlaced", Mode{RefreshNum: 60000, RefreshDen: 1001}, 2, 2},
		{"unspecified refresh", Mode{}, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg topology
			appendActive(&cfg, displayPath{}, TopologyPath{Mode: tc.mode, Scanline: tc.saved})
			if got := cfg.paths[0].Target.Scanline; got != tc.want {
				t.Fatalf("scanline = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSuperScreenReplayRoutes(t *testing.T) {
	idA := TargetIdentity{MonitorDevicePath: "Monitor-A", TargetID: 1}
	idB := TargetIdentity{MonitorDevicePath: "Monitor-B", TargetID: 2}
	a := TopologyPath{TargetIdentity: idA, SourceID: 7, CloneGroup: 1, Mode: mode(1920, 1080, 60), Rotation: 1, Scaling: 3, PixelFormat: 4}
	b := a
	b.TargetIdentity, b.CloneGroup, b.PositionX = idB, 2, -1920
	saved := TopologySnapshot{[]TopologyPath{a, b, {IsVirtual: true}, forcedHDMI()}}
	route := func(path string, src, tgt uint32) monitor {
		p := displayPath{Source: pathSource{Adapter: luid{11, 0}, ID: src}, Target: pathTarget{Adapter: luid{22, 0}, ID: tgt}}
		return monitor{topology: topology{paths: []displayPath{p}}, id: TargetIdentity{MonitorDevicePath: path, TargetID: tgt}}
	}
	// The first route for A would steal B's only source. The old LUIDs and
	// target IDs are deliberately different from the current adapter IDs.
	routes := []monitor{route("MONITOR-A", 7, 51), route("monitor-a", 8, 51), route("monitor-b", 7, 52)}
	cfg, err := replayConfig(saved, routes)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.paths) != 2 || len(cfg.modes) != 2 || cfg.paths[0].Source.ID != 8 || cfg.paths[1].Source.ID != 7 {
		t.Fatal(cfg)
	}
	for i, p := range cfg.paths {
		w := saved.Paths[i]
		if p.Target.ID != uint32(51+i) || p.Target.Adapter != (luid{22, 0}) || p.Target.Index != invalidIndex || p.Target.Rotation != w.Rotation || p.Target.Scaling != w.Scaling || *cfg.source(p.Source) != (sourceMode{1920, 1080, 4, w.PositionX, 0}) {
			t.Fatal(p)
		}
	}
	saved.Paths[1].CloneGroup = 1
	saved.Paths[1].PositionX = 0
	cfg, err = replayConfig(saved, routes)
	if err != nil || len(cfg.modes) != 1 || cfg.paths[0].Source.ID != 7 || cfg.paths[1].Source.Index != 0 {
		t.Fatal(cfg, err)
	}
	routes = append(routes, route("MONITOR-A", 9, 53))
	if _, err = replayConfig(saved, routes); err == nil {
		t.Fatal("accepted ambiguous identity")
	}
}

func TestSuperScreenReplayRetriesEnumerationAndApply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := TargetIdentity{MonitorDevicePath: "physical"}
		saved := TopologySnapshot{[]TopologyPath{{TargetIdentity: id, Mode: mode(1920, 1080, 60)}}}
		queries, applies, reads := 0, 0, 0
		err := replayTopology(saved, func() ([]monitor, error) {
			queries++
			switch queries {
			case 1:
				return nil, windows.ERROR_GEN_FAILURE
			case 2:
				return nil, windows.ERROR_INVALID_PARAMETER
			case 3:
				return nil, nil // monitor still missing
			}
			p := displayPath{Target: pathTarget{ID: uint32(queries)}}
			return []monitor{{topology: topology{paths: []displayPath{p}}, id: id}}, nil
		}, func(config topology) error {
			applies++
			if config.paths[0].Target.ID != uint32(queries) {
				t.Fatal("reused a stale CCD target")
			}
			if applies == 1 {
				return errors.Join(ErrTopologyValidationFailed, windows.ERROR_INVALID_PARAMETER)
			}
			return nil
		}, func() (TopologySnapshot, error) {
			reads++
			if reads == 1 {
				return TopologySnapshot{}, windows.ERROR_GEN_FAILURE
			}
			active := saved.Paths[0]
			active.TargetID = uint32(queries)
			return TopologySnapshot{[]TopologyPath{active}}, nil
		})
		if err != nil || queries != 5 || applies != 2 || reads != 2 {
			t.Fatal(err, queries, applies, reads)
		}
	})
}

func TestSuperScreenDatabaseWaitsForPhysicalWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		used, err := finishTopologyRestore(ErrTargetNotFound, func(...uintptr) (uintptr, uintptr, error) {
			calls++
			if calls == 1 {
				return uintptr(windows.ERROR_GEN_FAILURE), 0, nil
			}
			return 0, 0, nil
		}, func() (TopologySnapshot, error) {
			if time.Since(start) < 4*time.Second {
				return TopologySnapshot{}, windows.ERROR_INVALID_PARAMETER
			}
			return TopologySnapshot{[]TopologyPath{{}}}, nil
		})
		if !used || err != nil || calls != 2 {
			t.Fatal(used, err, calls)
		}
	})
}

func TestSuperScreenDatabaseRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		replayErr := errors.New("saved routes unavailable")
		for _, tc := range []struct {
			name       string
			replayErr  error
			databaseRC uintptr
			active     TopologyPath
			success    bool
		}{
			{"replay succeeded", nil, 0, TopologyPath{}, true},
			{"database succeeded", replayErr, 0, TopologyPath{TargetStatus: 1}, true},
			{"database rejected", replayErr, 87, TopologyPath{}, false},
			{"still virtual", replayErr, 0, TopologyPath{IsVirtual: true}, false},
			{"forced HDMI only", replayErr, 0, forcedHDMI(), false},
		} {
			calls, reads := 0, 0
			set := func(args ...uintptr) (uintptr, uintptr, error) {
				calls++
				if !slices.Equal(args, []uintptr{0, 0, 0, 0, 0x8f}) {
					t.Fatal(args)
				}
				return tc.databaseRC, 0, nil
			}
			used, err := finishTopologyRestore(tc.replayErr, set, func() (TopologySnapshot, error) {
				reads++
				return TopologySnapshot{Paths: []TopologyPath{tc.active}}, nil
			})
			if used != (tc.replayErr != nil) || (err == nil) != tc.success || (calls > 0) != used || (reads > 0) != (used && tc.databaseRC == 0) {
				t.Fatal(tc.name, used, calls, reads, err)
			}
		}
	})
}
