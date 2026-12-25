package windisplay

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestHardwareRenderGPU(t *testing.T) {
	active := TopologySnapshot{Paths: []TopologyPath{{IsVirtual: true, AdapterLUID: AdapterLUID{1, 0}}}}
	rejected := []renderGPU{
		{id: AdapterLUID{1, 0}, memory: 100},
		{id: AdapterLUID{2, 0}, path: `\\?\rOoT#diSPLAY#0000`, memory: 99},
		{id: AdapterLUID{3, 0}, name: "GameViewer Virtual Display Adapter", memory: 98},
		{id: AdapterLUID{4, 0}, vendor: 0x1414, memory: 97},
		{id: AdapterLUID{5, 0}, flags: 2, memory: 96},
		{id: AdapterLUID{6, 0}, name: "SudoMaker Virtual Display Adapter", memory: 95},
	}
	if _, err := selectRenderGPU(rejected, active); err == nil {
		t.Fatal("accepted a non-hardware GPU")
	}
	intel := renderGPU{id: AdapterLUID{7, 0}, vendor: 0x8086}
	discrete := renderGPU{id: AdapterLUID{8, 0}, vendor: 0x10de, memory: 16}
	for _, want := range []renderGPU{intel, discrete} {
		rejected = append(rejected, want)
		if id, err := selectRenderGPU(rejected, active); err != nil || id != want.id {
			t.Fatal(id, err)
		}
	}
}

func TestHeadlessSuperScreen(t *testing.T) {
	for _, name := range []string{"empty", "third party", "startup recovery", "physical returns", "lost", "remove failed", "target remains", "activation failed"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, b := superFixture(t)
				physical := b.active
				b.active = TopologySnapshot{}
				var req SuperScreenEnterRequest
				if name == "third party" {
					b.active.Paths = []TopologyPath{{IsVirtual: true, IsPrimary: true, OutputTechnology: 5, AdapterLUID: AdapterLUID{1, 0}, TargetIdentity: TargetIdentity{MonitorDevicePath: "GameViewer"}}}
					req = SuperScreenEnterRequest{Width: 2560, Height: 1600, RefreshHz: 120}
				}
				if name == "activation failed" {
					b.applyErr = ErrTopologyValidationFailed
				}
				gpu := AdapterLUID{8, 0}
				m.enumerateGPUs = func() ([]renderGPU, error) {
					return []renderGPU{{id: gpu}, {id: AdapterLUID{1, 0}, memory: 99, path: `ROOT\DISPLAY\0000`}}, nil
				}
				s, err := m.Enter(t.Context(), req)
				if name == "activation failed" {
					pending, jerr := m.HasPendingRestore()
					if !errors.Is(err, b.applyErr) || pending || jerr != nil || len(p.removed) != 1 {
						t.Fatal(s, err, pending, jerr)
					}
					return
				}
				if err != nil || !s.Active || p.spec.RenderAdapter == nil || *p.spec.RenderAdapter != gpu {
					t.Fatal(s, p.spec, err)
				}
				want := Mode{Width: 1920, Height: 1080, RefreshHz: 60}
				if req.Width != 0 {
					want = Mode{Width: req.Width, Height: req.Height, RefreshHz: req.RefreshHz}
				}
				if !sameMode(s.Snapshot.CurrentMode, want) {
					t.Fatal(s)
				}
				rec, pending, err := b.journal.Load()
				if err != nil || !pending || !rec.Headless || rec.SavedTopology.physicalCount() != 0 {
					t.Fatal(rec, pending, err)
				}
				rec.Headless = false
				if rec.validate() == nil {
					t.Fatal("empty legacy baseline accepted")
				}
				switch name {
				case "startup recovery":
					m = NewSuperScreenManagerWithDeps(p, b, b.journal)
				case "physical returns":
					b.active, b.skipRestore = physical, true
				case "lost":
					b.active = TopologySnapshot{}
					if status := m.Status(); status.Active || status.HasPendingRestore || len(p.removed) != 1 {
						t.Fatal(status)
					}
					return
				case "remove failed":
					p.removeErr = errors.New("driver unavailable")
				case "target remains":
					b.skipRestore = true
					b.active.Paths[0].TargetID = p.target.TargetID
				}
				r, err := m.RecoverPending(t.Context())
				pending, jerr := m.HasPendingRestore()
				fail := name == "remove failed" || name == "target remains"
				if !r.Headless || r.Restored == fail || (err != nil) != fail || pending != fail || jerr != nil || len(p.removed) != 1 {
					t.Fatal(r, err, pending, jerr, p.removed)
				}
				if (r.PhysicalActiveCount != 0) != (name == "physical returns") {
					t.Fatal(r)
				}
				if name == "third party" && (len(b.saved.Paths) != 1 || !b.saved.Paths[0].IsVirtual) {
					t.Fatal(b.saved)
				}
				if !fail {
					if again, err := m.Exit(t.Context()); err != nil || again.HadPending || len(p.removed) != 1 {
						t.Fatal(again, err)
					}
				}
			})
		})
	}
}

func forcedHDMI() TopologyPath {
	return TopologyPath{
		IsPrimary: true, AdapterLUID: AdapterLUID{8, 0},
		OutputTechnology: 5, TargetStatus: 0x11,
		Mode: mode(1024, 768, 60),
	}
}

func TestHeadlessForcedHDMI(t *testing.T) {
	ghost := forcedHDMI()
	gameViewer := TopologyPath{IsVirtual: true, TargetStatus: 1, TargetIdentity: TargetIdentity{MonitorDevicePath: "GameViewer"}}
	for _, tc := range []struct {
		name               string
		automatic, restart bool
		after              TopologyPath
		removeErr          error
		remains            bool
	}{
		{name: "exit to ghost", after: ghost},
		{name: "automatic exit to GameViewer", automatic: true, after: gameViewer},
		{name: "startup recovery", automatic: true, restart: true, after: ghost},
		{name: "remove failed", after: ghost, removeErr: errors.New("driver unavailable")},
		{name: "target remains", automatic: true, restart: true, remains: true,
			after: TopologyPath{IsVirtual: true, IsSudoVDA: true, TargetStatus: 1,
				TargetIdentity: TargetIdentity{MonitorDevicePath: "DISPLAY#SMKD1CE#session"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, b := superFixture(t)
				p.target.MonitorDevicePath = "DISPLAY#SMKD1CE#session"
				b.active.Paths = []TopologyPath{ghost}
				if active, err := m.HasActiveOutputs(); err != nil || active {
					t.Fatal("forced HDMI prevented automatic startup", err)
				}
				enumerated := false
				m.enumerateGPUs = func() ([]renderGPU, error) {
					enumerated = true
					return []renderGPU{{id: ghost.AdapterLUID}}, nil
				}
				state, err := m.Enter(t.Context(), SuperScreenEnterRequest{OnlyIfNoOutputs: tc.automatic})
				if err != nil || !state.Active || !enumerated || p.spec.RenderAdapter == nil || *p.spec.RenderAdapter != ghost.AdapterLUID ||
					p.spec.Width != 1920 || p.spec.Height != 1080 {
					t.Fatal(state, p.spec, enumerated, err)
				}
				rec, pending, err := b.journal.Load()
				if err != nil || !pending || !rec.Headless || len(rec.SavedTopology.Paths) != 1 || rec.SavedTopology.Paths[0] != ghost {
					t.Fatal(rec, pending, err)
				}
				b.active.Paths, b.skipRestore = []TopologyPath{tc.after}, true
				p.removeErr = tc.removeErr
				exit := m.Exit
				if tc.restart {
					exit = NewSuperScreenManagerWithDeps(p, b, b.journal).RecoverPending
				}
				r, err := exit(t.Context())
				_, pending, journalErr := b.journal.Load()
				fail := tc.removeErr != nil || tc.remains
				if !r.HadPending || !r.Headless || r.Restored == fail || r.PhysicalActiveCount != 0 || r.UsedDatabaseFallback ||
					(err != nil) != fail || pending != fail || journalErr != nil || len(p.removed) != 1 || p.removed[0] != p.target.MonitorGUID {
					t.Fatal(r, err, pending, journalErr, p.removed)
				}
			})
		})
	}
}

type legacySudoVDAProvider struct{ *testProvider }

func (legacySudoVDAProvider) Name() string { return "SudoVDA" }

// Use the on-disk v1 layout, bypassing the current Save validation.
func TestLegacyForcedHDMIJournal(t *testing.T) {
	const legacy = `{
		"Version":1,"ProviderName":"SudoVDA","VirtualMonitorGUID":"0000002a-0000-0000-0000-000000000000",
		"VirtualTarget":{"AdapterLUID":{"LowPart":1,"HighPart":0},"TargetID":3,
			"MonitorGUID":[42,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0],
			"GdiDeviceName":"display2","MonitorDevicePath":"DISPLAY#SMKD1CE#session"},
		"SavedTopology":{"Paths":[PATHS]}
	}`
	const ghost = `{
		"TargetIdentity":{"MonitorDevicePath":"","FriendlyName":"","GdiDeviceName":"display1",
			"TargetID":4,"EDIDManufactureID":0,"EDIDProductCodeID":0},
		"AdapterLUID":{"LowPart":8,"HighPart":0},"SourceID":0,"TargetID":4,
		"OutputTechnology":5,"TargetStatus":17,"IsVirtual":false,"IsPrimary":true,
		"Mode":{"Width":1024,"Height":768,"RefreshHz":60,"RefreshNum":60,"RefreshDen":1,"BitsPerPel":32,"Rotation":1},
		"PositionX":0,"PositionY":0,"Rotation":1,"Scaling":128,"CloneGroup":1,"PixelFormat":4,"Scanline":1
	}`
	const virtual = `{"IsVirtual":true,"TargetStatus":1,"TargetIdentity":{"MonitorDevicePath":"GameViewer"}}`
	for _, tc := range []struct {
		name, paths            string
		explicitFalse, invalid bool
	}{
		{"omitted headless", ghost, false, false},
		{"explicit false with virtual", virtual + "," + ghost, true, false},
		{"multiple forced connectors", ghost + `,{"IsVirtual":false,"TargetID":5,"TargetStatus":16}`, false, false},
		{"empty", "", false, true},
		{"virtual only", virtual, true, true},
		{"forced virtual only", `{"IsVirtual":true,"TargetStatus":17}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, p, b := superFixture(t)
			m.provider = legacySudoVDAProvider{p}
			data := strings.Replace(legacy, "PATHS", tc.paths, 1)
			if tc.explicitFalse {
				data = strings.Replace(data, "{", `{"Headless":false,`, 1)
			}
			if err := os.WriteFile(b.journal.Path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			rec, pending, err := b.journal.Load()
			if !pending || (err != nil) != tc.invalid {
				t.Fatal(rec, pending, err)
			}
			if tc.invalid {
				return
			}
			if !rec.Headless || rec.validate() != nil {
				t.Fatal("legacy forced baseline was not upgraded", rec)
			}
			rec.Headless = false
			if b.journal.Save(rec) == nil {
				t.Fatal("Save accepted a forced-only physical baseline")
			}
			b.active.Paths = []TopologyPath{{IsVirtual: true, TargetStatus: 1, TargetIdentity: TargetIdentity{MonitorDevicePath: "GameViewer"}}}
			b.skipRestore = true
			recoverPending := m.RecoverPending
			if tc.explicitFalse {
				recoverPending = m.Exit
			}
			r, err := recoverPending(t.Context())
			if err != nil || !r.Headless || !r.Restored || r.PhysicalActiveCount != 0 || len(p.removed) != 1 ||
				p.removed[0] != rec.VirtualTarget.MonitorGUID || m.Status().HasPendingRestore {
				t.Fatal(r, err, p.removed)
			}
		})
	}
}

func TestForcedHDMIWithLiveMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, b := superFixture(t)
		live := b.active.Paths[0]
		live.TargetStatus = 1
		b.active.Paths = []TopologyPath{forcedHDMI(), live}
		if state, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil || !state.Active ||
			p.spec.RenderAdapter == nil || *p.spec.RenderAdapter != live.AdapterLUID {
			t.Fatal(state, p.spec, err)
		}
		rec, pending, err := b.journal.Load()
		if err != nil || !pending || rec.Headless || rec.SavedTopology.physicalCount() != 1 {
			t.Fatal(rec, pending, err)
		}
		// Even a retained identity and mode cannot stand in for the live monitor.
		b.skipRestore = true
		b.active.Paths = []TopologyPath{live}
		b.active.Paths[0].TargetStatus = 0x11
		if r, err := m.Exit(t.Context()); err == nil || r.Restored || r.PhysicalActiveCount != 0 || !m.Status().HasPendingRestore {
			t.Fatal(r, err)
		}
		b.active.Paths[0] = live
		if r, err := m.RecoverPending(t.Context()); err != nil || !r.Restored || !r.AlreadyPhysical || r.PhysicalActiveCount != 1 || m.Status().HasPendingRestore {
			t.Fatal(r, err)
		}
	})
}

func departedSudoVDA() TopologyPath {
	return TopologyPath{
		IsVirtual: true, IsSudoVDA: true, IsPrimary: true,
		AdapterLUID: AdapterLUID{1, 0}, TargetID: 3, TargetStatus: 0x11,
		TargetIdentity: TargetIdentity{TargetID: 3, EDIDManufactureID: 0xAB4D, EDIDProductCodeID: 0xD1CE},
	}
}

func TestHeadlessDepartedSudoVDA(t *testing.T) {
	for _, scenario := range []string{"exit", "active loss", "startup recovery"} {
		t.Run(scenario, func(t *testing.T) {
			m, p, b := superFixture(t)
			ghost := departedSudoVDA()
			departed := TopologySnapshot{Paths: []TopologyPath{ghost}}
			b.active = TopologySnapshot{}
			m.topo = &partialTopology{testTopology: b, afterReplay: departed}
			gpu := AdapterLUID{8, 0}
			m.enumerateGPUs = func() ([]renderGPU, error) {
				return []renderGPU{{id: ghost.AdapterLUID, memory: 99}, {id: gpu}}, nil
			}
			p.timeout = time.Second
			p.target.AdapterLUID, p.target.MonitorDevicePath = ghost.AdapterLUID, "DISPLAY#SMKD1CE#first"
			defer m.Close()
			req := SuperScreenEnterRequest{OnlyIfNoOutputs: true}
			first, err := m.Enter(t.Context(), req)
			if err != nil || !first.Active || m.stopPing == nil {
				t.Fatal(first, err)
			}
			live := ghost
			live.TargetStatus, live.TargetIdentity.MonitorDevicePath = 1, first.Target.MonitorDevicePath
			b.active.Paths[0] = live
			if active, err := m.HasActiveOutputs(); err != nil || !active {
				t.Fatal("live SudoVDA was ignored", err)
			}

			switch scenario {
			case "exit":
				r, err := m.Exit(t.Context())
				if err != nil || !r.Restored || !r.Headless || r.PhysicalActiveCount != 0 {
					t.Fatal(r, err)
				}
			case "active loss":
				// Enter must reconcile the lost target without a preceding Exit.
				b.active = departed
			case "startup recovery":
				m.stopWatchdog()
				b.active, p.removeErr = departed, syscall.Errno(1168)
				restarted := NewSuperScreenManagerWithDeps(p, m.topo, b.journal)
				if _, err := restarted.Enter(t.Context(), req); err == nil || p.created != 1 {
					t.Fatal("bypassed pending journal", err)
				}
				r, err := restarted.RecoverPending(t.Context())
				if err != nil || !r.Headless || !r.Restored || len(p.removed) != 1 {
					t.Fatal(r, err, p.removed)
				}
				if pending, err := restarted.HasPendingRestore(); err != nil || pending {
					t.Fatal("pending journal after recovery", err)
				}
				return
			}
			if scenario == "exit" {
				if pending, err := m.HasPendingRestore(); err != nil || pending || m.Active() || m.target != (VirtualTarget{}) || m.stopPing != nil {
					t.Fatal("exit did not retire the session", pending, err)
				}
			}
			if active, err := m.HasActiveOutputs(); err != nil || active {
				t.Fatal("ghost prevented automatic startup", err)
			}
			p.target.MonitorGUID[0]++
			p.target.MonitorDevicePath = "DISPLAY#SMKD1CE#second"
			second, err := m.Enter(t.Context(), req)
			if err != nil || !second.Active || second.Target != p.target || p.created != 2 || m.stopPing == nil ||
				len(p.removed) != 1 || p.removed[0] != first.Target.MonitorGUID || *p.spec.RenderAdapter != gpu {
				t.Fatal(second, err, p.created, p.removed)
			}
			rec, pending, err := b.journal.Load()
			if err != nil || !pending || !rec.Headless || rec.VirtualTarget != second.Target ||
				len(rec.SavedTopology.Paths) != 1 || rec.SavedTopology.Paths[0] != ghost {
				t.Fatal("wrong second session baseline", rec, pending, err)
			}
		})
	}
}

func TestHeadlessStartupRechecksOutputs(t *testing.T) {
	m, p, b := superFixture(t)
	m.enumerateGPUs = func() ([]renderGPU, error) { return nil, errors.New("no hardware") }
	if s, err := m.Enter(t.Context(), SuperScreenEnterRequest{OnlyIfNoOutputs: true}); err != nil || s.Active || p.created != 0 {
		t.Fatal(s, err)
	}
	b.active = TopologySnapshot{}
	if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err == nil || p.created != 0 {
		t.Fatal("created without GPU")
	}
}
