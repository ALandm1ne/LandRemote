package windisplay

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type testProvider struct {
	unavailable bool
	target      VirtualTarget
	created     int
	spec        VirtualDisplaySpec
	removed     [][16]byte
	removeErr   error
	pings       int
	timeout     time.Duration
}

func (*testProvider) Name() string      { return "test" }
func (p *testProvider) Available() bool { return !p.unavailable }
func (p *testProvider) Create(_ context.Context, s VirtualDisplaySpec) (VirtualTarget, error) {
	p.created++
	p.spec = s
	return p.target, nil
}
func (p *testProvider) Remove(_ context.Context, g [16]byte) error {
	p.removed = append(p.removed, g)
	return p.removeErr
}
func (p *testProvider) WatchdogTimeout(context.Context) (time.Duration, error) { return p.timeout, nil }
func (p *testProvider) Ping(context.Context) error                             { p.pings++; return nil }
func (*testProvider) Close() error                                             { return nil }

type testTopology struct {
	active, saved         TopologySnapshot
	snap                  Snapshot
	journal               FileSuperScreenJournal
	applyErr, restoreErr  error
	loseOnSet             *TopologySnapshot
	fallback, skipRestore bool
}

func (b *testTopology) QueryActiveTopology() (TopologySnapshot, error) { return b.active, nil }
func (b *testTopology) ApplyVirtualOnly(v VirtualTarget, m Mode) error {
	rec, ok, err := b.journal.Load()
	if err != nil || !ok || rec.VirtualTarget != v || !reflect.DeepEqual(rec.SavedTopology, b.active) {
		panic("virtual-only apply without matching durable physical baseline")
	}
	b.active = TopologySnapshot{[]TopologyPath{{IsVirtual: true, Mode: m}}}
	b.snap.CurrentMode = m
	return b.applyErr
}
func (b *testTopology) RestoreTopology(s TopologySnapshot) (bool, error) {
	b.saved = s
	if b.restoreErr == nil && !b.skipRestore {
		b.active = s
	}
	return b.fallback, b.restoreErr
}
func (b *testTopology) QueryVirtualTarget(VirtualTarget) (Snapshot, error) {
	for _, p := range b.active.Paths {
		if p.IsVirtual && !p.isGhost() {
			return b.snap, nil
		}
	}
	return Snapshot{}, ErrTargetNotFound
}
func (b *testTopology) SetVirtualMode(_ VirtualTarget, m Mode) error {
	if b.loseOnSet != nil {
		b.active = *b.loseOnSet
		return errors.New("mode switch failed")
	}
	b.snap.CurrentMode = m
	return nil
}
func (b *testTopology) SetVirtualDPI(_ VirtualTarget, sid string, p uint32, r int32) error {
	if sid != b.snap.UserSID {
		return errors.New("wrong user")
	}
	b.snap.DPI.CurrentPercent, b.snap.DPI.CurrentRel = p, r
	return nil
}
func superFixture(t *testing.T) (*SuperScreenManager, *testProvider, *testTopology) {
	t.Helper()
	p := &testProvider{target: VirtualTarget{MonitorGUID: [16]byte{42}, TargetID: 3}}
	s := initial()
	b := &testTopology{journal: FileSuperScreenJournal{filepath.Join(t.TempDir(), SuperScreenJournalFilename)}, snap: s, active: TopologySnapshot{[]TopologyPath{{IsPrimary: true, AdapterLUID: AdapterLUID{5, 6}, TargetIdentity: s.Target, Mode: s.CurrentMode}}}}
	return NewSuperScreenManagerWithDeps(p, b, b.journal), p, b
}
func TestSuperScreenLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		m, p, b := superFixture(t)
		p.timeout = time.Second
		baseline := b.active
		state, err := m.Enter(ctx, SuperScreenEnterRequest{})
		if err != nil || !m.Active() || !state.Active || !m.Status().HasPendingRestore || *p.spec.RenderAdapter != baseline.Paths[0].AdapterLUID || p.spec.RefreshHz != 60 {
			t.Fatal(state, err)
		}
		time.Sleep(501 * time.Millisecond)
		synctest.Wait()
		if p.pings != 1 {
			t.Fatal(p.pings)
		}
		r, err := m.ApplyVirtual(ctx, ApplyRequest{Width: 1280, Height: 720, RefreshHz: 50, DPIPercent: 175})
		if err != nil || !r.ResolutionChanged || !r.DPIChanged || r.AppliedDPI.CurrentPercent != 175 || r.AppliedMode.RefreshHz != 50 {
			t.Fatal(r, err)
		}
		state, err = m.Enter(ctx, SuperScreenEnterRequest{RefreshHz: 70, DPIRecommended: true})
		if err != nil || p.created != 1 || state.Snapshot.CurrentMode.RefreshHz != 70 || state.Snapshot.DPI.CurrentPercent != 150 {
			t.Fatal(state, err)
		}
		result, err := m.Exit(ctx)
		if err != nil || !result.Restored || result.PhysicalActiveCount != 1 || m.Active() || !reflect.DeepEqual(b.saved, baseline) || !reflect.DeepEqual(p.removed, [][16]byte{p.target.MonitorGUID}) {
			t.Fatal(result, err)
		}
		time.Sleep(3 * time.Second)
		if p.pings != 1 {
			t.Fatal("watchdog survived exit")
		}
		if _, err = os.Stat(b.journal.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if _, err = m.ApplyVirtual(ctx, ApplyRequest{}); !errors.Is(err, ErrVirtualDisplayNotActive) {
			t.Fatal(err)
		}
	})
}

type wakingTopology struct {
	*testTopology
	reads int
}

func (b *wakingTopology) QueryActiveTopology() (TopologySnapshot, error) {
	if len(b.saved.Paths) > 0 {
		b.reads++
		switch b.reads {
		case 1:
			return TopologySnapshot{}, syscall.Errno(31)
		case 2:
			return TopologySnapshot{}, syscall.Errno(87)
		}
	}
	return b.testTopology.QueryActiveTopology()
}

func TestSuperScreenExitRetriesFinalReadback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, b := superFixture(t)
		waking := &wakingTopology{testTopology: b}
		m.topo = waking
		if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
			t.Fatal(err)
		}
		r, err := m.Exit(t.Context())
		pending, journalErr := m.HasPendingRestore()
		if err != nil || !r.Restored || r.PhysicalActiveCount != 1 || pending || journalErr != nil || waking.reads != 3 || len(p.removed) != 1 {
			t.Fatal(r, err, pending, journalErr, waking.reads, p.removed)
		}
	})
}

// A database fallback can wake only part of the desktop. Even an exact
// replay can regress when a later PnP notification changes the final read.
type partialTopology struct {
	*testTopology
	afterReplay TopologySnapshot
	replays     int
}

func (b *partialTopology) RestoreTopology(saved TopologySnapshot) (bool, error) {
	b.replays++
	b.active = b.afterReplay
	return b.fallback, nil
}

func TestSuperScreenVerifiesFinalPhysicalTopology(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
		degrade  func([]TopologyPath) []TopologyPath
	}{
		{"database single output", true, func(p []TopologyPath) []TopologyPath { return p[:1] }},
		{"database wrong refresh", true, func(p []TopologyPath) []TopologyPath { p[1].Mode.RefreshHz = 75; return p }},
		{"database residual virtual", true, func(p []TopologyPath) []TopologyPath {
			return append(p, TopologyPath{IsVirtual: true, TargetID: 3})
		}},
		{"physical plus departed virtual ghost", false, func(p []TopologyPath) []TopologyPath {
			return append(p, departedSudoVDA())
		}},
		{"PnP loses output after exact replay", false, func(p []TopologyPath) []TopologyPath { return p[:1] }},
		{"fractional refresh rounded up", false, func(p []TopologyPath) []TopologyPath {
			p[0].Mode.RefreshNum, p[0].Mode.RefreshDen = 60, 1
			return p
		}},
		{"wrong monitor", false, func(p []TopologyPath) []TopologyPath { p[1].TargetIdentity.MonitorDevicePath = "other"; return p }},
		{"duplicate monitor", false, func(p []TopologyPath) []TopologyPath { p[1].TargetIdentity = p[0].TargetIdentity; return p }},
		{"wrong position", false, func(p []TopologyPath) []TopologyPath { p[1].PositionX++; return p }},
		{"wrong rotation", false, func(p []TopologyPath) []TopologyPath { p[1].Rotation++; return p }},
		{"wrong scaling", false, func(p []TopologyPath) []TopologyPath { p[1].Scaling++; return p }},
		{"cloned output", false, func(p []TopologyPath) []TopologyPath { p[1].CloneGroup = p[0].CloneGroup; return p }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, b := superFixture(t)
				b.active.Paths[0].CloneGroup = 1
				b.active.Paths = append(b.active.Paths, TopologyPath{
					TargetIdentity: TargetIdentity{MonitorDevicePath: "monitor-B"},
					Mode:           mode(1920, 1080, 60), PositionX: 1920, CloneGroup: 2,
				})
				saved := b.active
				b.fallback = tc.fallback
				partial := &partialTopology{testTopology: b, afterReplay: TopologySnapshot{tc.degrade(slices.Clone(saved.Paths))}}
				m.topo = partial
				if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
					t.Fatal(err)
				}
				r, err := m.Exit(t.Context())
				s := m.Status()
				if err == nil || r.Restored || r.UsedDatabaseFallback != tc.fallback || r.PhysicalActiveCount != b.active.physicalCount() ||
					!s.HasPendingRestore || s.DegradedReason == "" {
					t.Fatal("unverified recovery", r, err, s)
				}
				if b.active.physicalCount() == len(b.active.Paths) {
					if s.Active {
						t.Fatal("physical-only fallback still reported as virtual")
					}
					r, err = m.RecoverPending(t.Context())
					if err == nil || r.Restored || partial.replays != 1 || len(p.removed) != 1 {
						t.Fatal("repeatedly disturbed a usable physical output", r, err, partial.replays, p.removed)
					}
				}
				// Both outputs return with new adapter, target and clone IDs, in reverse order.
				b.active = TopologySnapshot{slices.Clone(saved.Paths)}
				b.active.Paths[0].Mode.RefreshNum *= 2
				b.active.Paths[0].Mode.RefreshDen *= 2
				for i := range b.active.Paths {
					path := &b.active.Paths[i]
					path.AdapterLUID.LowPart = 99
					path.TargetID = uint32(50 + i)
					path.TargetIdentity.TargetID = path.TargetID
					path.CloneGroup += 2
				}
				slices.Reverse(b.active.Paths)
				r, err = m.RecoverPending(t.Context())
				s = m.Status()
				if err != nil || !r.Restored || r.PhysicalActiveCount != 2 || s.HasPendingRestore || s.DegradedReason != "" ||
					s.Active || partial.replays != 1 || len(p.removed) != 1 {
					t.Fatal("failed to recognize restored topology", r, err, s, partial.replays, p.removed)
				}
			})
		})
	}
}

func TestSuperScreenPartialReplayBackoff(t *testing.T) {
	for _, scenario := range []string{"physical remains", "all dark"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _, b := superFixture(t)
				saved := b.active
				partial := &partialTopology{testTopology: b, afterReplay: TopologySnapshot{slices.Clone(saved.Paths)}}
				partial.afterReplay.Paths[0].PositionX++
				m.topo = partial
				if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
					t.Fatal(err)
				}
				if _, err := m.Exit(t.Context()); err == nil {
					t.Fatal("accepted wrong position")
				}
				partial.afterReplay = saved
				if scenario == "all dark" {
					b.active = TopologySnapshot{}
				} else {
					time.Sleep(29 * time.Second)
					if _, err := m.RecoverPending(t.Context()); err == nil || partial.replays != 1 {
						t.Fatal("reconfigured physical output during backoff", err, partial.replays)
					}
					time.Sleep(time.Second)
				}
				r, err := m.RecoverPending(t.Context())
				if err != nil || !r.Restored || partial.replays != 2 || m.Status().HasPendingRestore {
					t.Fatal(r, err, partial.replays)
				}
			})
		})
	}
}

func TestSuperScreenKnownTargetIsNotPhysical(t *testing.T) {
	saved := TopologySnapshot{[]TopologyPath{{TargetIdentity: initial().Target, Mode: initial().CurrentMode}}}
	rec := SuperScreenJournalRecord{SavedTopology: saved, VirtualTarget: VirtualTarget{TargetID: 3}}
	active := TopologySnapshot{slices.Clone(saved.Paths)}
	active.Paths[0].TargetID = rec.VirtualTarget.TargetID
	if count, err := rec.verifyPhysical(active, nil); count != 0 || err == nil {
		t.Fatal("counted the session target as physical", count, err)
	}
}

func TestSuperScreenRemovalFailure(t *testing.T) {
	m, p, b := superFixture(t)
	if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
		t.Fatal(err)
	}
	p.removeErr = errors.New("driver removal failed")
	r, err := m.Exit(t.Context())
	if !errors.Is(err, p.removeErr) || r.Restored || r.PhysicalActiveCount != 1 || !m.Status().HasPendingRestore {
		t.Fatal("removal failure lost or physical fallback skipped", r, err)
	}
	// The watchdog has since retired the target. No replay is needed.
	p.removeErr = ErrTargetNotFound
	b.restoreErr = errors.New("unexpected replay")
	r, err = m.RecoverPending(t.Context())
	if err != nil || !r.Restored || m.Status().HasPendingRestore || len(p.removed) != 2 {
		t.Fatal(r, err, p.removed)
	}
}

func TestSuperScreenRemovalRetriesVisibleSessionTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, b := superFixture(t)
		if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
			t.Fatal(err)
		}
		// A successful Remove return can precede or contradict PnP.
		b.active.Paths[0].TargetID = p.target.TargetID
		b.skipRestore = true
		if r, err := m.Exit(t.Context()); err == nil || r.Restored || len(p.removed) != 1 {
			t.Fatal(r, err, p.removed)
		}
		b.skipRestore = false
		if r, err := m.Exit(t.Context()); err != nil || !r.Restored || len(p.removed) != 2 {
			t.Fatal(r, err, p.removed)
		}
	})
}

func TestSuperScreenRollback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		m, p, b := superFixture(t)
		b.applyErr = ErrTopologyValidationFailed
		if fail {
			b.restoreErr = errors.New("restore failed")
		}
		state, err := m.Enter(context.Background(), SuperScreenEnterRequest{})
		pending, jerr := m.HasPendingRestore()
		if !state.TopologyAttempted || !errors.Is(err, b.applyErr) || jerr != nil || pending != fail || m.Active() || len(p.removed) != 1 || b.saved.physicalCount() != 1 {
			t.Fatal(err, pending, jerr)
		}
	}
}
func TestSuperScreenRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		fresh, fallback, fail, skip bool
	}{
		{"database fallback on exit", false, true, false, false}, {"startup", true, false, false, false}, {"both restore steps fail", true, true, true, false}, {"physical readback missing", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m, p, b := superFixture(t)
			if r, err := m.RecoverPending(ctx); err != nil || r.HadPending {
				t.Fatal(r, err)
			}
			if _, err := m.Enter(ctx, SuperScreenEnterRequest{}); err != nil {
				t.Fatal(err)
			}
			if tc.fresh {
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				p = &testProvider{}
				m = NewSuperScreenManagerWithDeps(p, b, b.journal)
				if _, err := m.Enter(ctx, SuperScreenEnterRequest{}); err == nil || p.created != 0 {
					t.Fatal("overwrote pending baseline")
				}
			}
			b.fallback, b.skipRestore = tc.fallback, tc.skip
			if tc.fail {
				b.restoreErr = errors.New("database restore failed")
			}
			r, err := m.RecoverPending(ctx)
			failed := tc.fail || tc.skip
			pending, jerr := m.HasPendingRestore()
			if jerr != nil || pending != failed || (err != nil) != failed || r.Restored == failed || !r.HadPending || r.UsedDatabaseFallback != tc.fallback || len(p.removed) != 1 || p.removed[0] != ([16]byte{42}) {
				t.Fatal(r, pending, err, jerr)
			}
		})
	}
}
func TestSuperScreenUnavailable(t *testing.T) {
	m, p, _ := superFixture(t)
	p.unavailable = true
	_, err := m.Enter(context.Background(), SuperScreenEnterRequest{})
	pending, jerr := m.HasPendingRestore()
	if !errors.Is(err, ErrVirtualDisplayUnavailable) || pending || jerr != nil || p.created != 0 {
		t.Fatal(err, jerr)
	}
}

type failSuperSave struct{ FileSuperScreenJournal }

func (failSuperSave) Save(SuperScreenJournalRecord) error {
	return errors.New("simulated disk write failure")
}

func TestSuperScreenJournalFailures(t *testing.T) {
	ctx := context.Background()
	m, p, b := superFixture(t)
	m.journal = failSuperSave{b.journal}
	if _, err := m.Enter(ctx, SuperScreenEnterRequest{}); err == nil || len(p.removed) != 1 || b.active.physicalCount() != 1 {
		t.Fatal("enter survived journal failure", err)
	}
	m.journal = b.journal
	b.snap.DPI = DPIScaleState{}
	s, err := m.Enter(ctx, SuperScreenEnterRequest{DPIPercent: 125})
	if err != nil || !s.Active || s.DegradedReason != "dpi_unsupported" {
		t.Fatal(s, err)
	}
	data, err := os.ReadFile(b.journal.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{append(bytes.Clone(data), '0'), bytes.Replace(data, []byte(`"Version":1`), []byte(`"Version":2`), 1), bytes.Replace(data, []byte(`"Version":1`), []byte(`"Unknown":1,"Version":1`), 1)} {
		if err := os.WriteFile(b.journal.Path, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if r, err := m.RecoverPending(ctx); err == nil || !r.HadPending || len(p.removed) != 1 {
			t.Fatal(r, err)
		}
		got, err := os.ReadFile(b.journal.Path)
		if err != nil || !bytes.Equal(got, bad) {
			t.Fatal("failed recovery changed journal", err)
		}
	}
}

func TestVirtualModeRefresh(t *testing.T) {
	for _, size := range [][2]uint32{{3840, 2160}, {3840, 2400}, {2560, 1600}} {
		w, h := size[0], size[1]
		limit := uint32(60)
		if w == 2560 {
			limit = 120
		}
		for _, tc := range []struct{ explicit, hint, want uint32 }{{0, 0, limit}, {0, 480, limit}, {0, 50, 50}, {240, 60, 240}} {
			m, p, b := superFixture(t)
			b.active.Paths[0].Mode.RefreshHz = 480
			s, err := m.Enter(t.Context(), SuperScreenEnterRequest{Width: w, Height: h, RefreshHz: tc.explicit, PreferredRefreshHz: tc.hint})
			if err != nil || p.spec.RefreshHz != tc.want || s.Snapshot.CurrentMode.RefreshHz != tc.want {
				t.Fatal(size, tc, s, err)
			}
		}
		m, _, b := superFixture(t)
		if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{RefreshHz: 480}); err != nil {
			t.Fatal(err)
		}
		b.snap.SupportedModes = []Mode{mode(w, h, 480), mode(w, h, 240)}
		req := ApplyRequest{Width: w, Height: h}
		if _, err := m.ApplyVirtual(t.Context(), req); !errors.Is(err, ErrUnsupportedRefreshRate) || b.snap.CurrentMode.Width == w {
			t.Fatal("unsafe default", err)
		}
		b.snap.SupportedModes = append(b.snap.SupportedModes, mode(w, h, limit-1))
		r, err := m.ApplyVirtual(t.Context(), req)
		if err != nil || r.AppliedMode.RefreshHz != limit-1 {
			t.Fatal(r, err)
		}
		req.RefreshHz = 240
		r, err = m.ApplyVirtual(t.Context(), req)
		if err != nil || r.AppliedMode.RefreshHz != 240 {
			t.Fatal(r, err)
		}
		r, err = m.ApplyVirtual(t.Context(), ApplyRequest{DPIRecommended: true})
		if err != nil || r.AppliedMode.RefreshHz != 240 {
			t.Fatal("DPI-only changed refresh", r, err)
		}
	}
}

func TestLostVirtualTarget(t *testing.T) {
	for _, op := range []string{"status", "apply", "enter", "exit", "during switch", "restore failed", "no physical"} {
		t.Run(op, func(t *testing.T) {
			m, p, b := superFixture(t)
			baseline := b.active
			if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
				t.Fatal(err)
			}
			b.active = baseline
			switch op {
			case "status":
				state := m.Status()
				if state.Active || state.HasPendingRestore || state.DegradedReason == "" {
					t.Fatal(state)
				}
			case "apply":
				if _, err := m.ApplyVirtual(t.Context(), ApplyRequest{}); !errors.Is(err, ErrTargetNotFound) {
					t.Fatal(err)
				}
			case "enter":
				// Enter itself must reconcile before allocating the new target.
			case "exit":
				r, err := m.Exit(t.Context())
				if err != nil || !r.AlreadyPhysical || !r.Restored {
					t.Fatal(r, err)
				}
			case "during switch":
				b.active = TopologySnapshot{[]TopologyPath{{IsVirtual: true}}}
				b.loseOnSet = &baseline
				if _, err := m.ApplyVirtual(t.Context(), ApplyRequest{Width: 1280, Height: 720}); !errors.Is(err, ErrTargetNotFound) {
					t.Fatal(err)
				}
			case "restore failed":
				b.active = TopologySnapshot{[]TopologyPath{{IsPrimary: true, Mode: mode(1280, 720, 60)}}}
				b.restoreErr = errors.New("restore failed")
				s := m.Status()
				if !s.Active || !s.HasPendingRestore {
					t.Fatal("lost journal after failed replay", s)
				}
				b.restoreErr = nil
				if s = m.Status(); s.Active || s.HasPendingRestore || !reflect.DeepEqual(b.active, baseline) {
					t.Fatal(s, b.active)
				}
			case "no physical":
				b.active = TopologySnapshot{}
				s := m.Status()
				if !s.Active || !s.HasPendingRestore || len(p.removed) != 0 {
					t.Fatal("premature recovery", s)
				}
				b.active = baseline
				m.Status()
			}
			if op != "enter" && (m.Active() || len(p.removed) != 1 && op != "restore failed") {
				t.Fatal(m.Active(), p.removed)
			}
			s, err := m.Enter(t.Context(), SuperScreenEnterRequest{})
			if err != nil || !s.Active || p.created != 2 {
				t.Fatal(s, p.created, err)
			}
		})
	}
}

func TestLostVirtualTargetDiagnostic(t *testing.T) {
	for _, clearBy := range []string{"enter", "exit"} {
		t.Run(clearBy, func(t *testing.T) {
			m, _, b := superFixture(t)
			baseline := b.active
			var lines []string
			m.log = func(s string) { lines = append(lines, s) }
			if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err != nil {
				t.Fatal(err)
			}
			lines = nil
			b.active = TopologySnapshot{}
			if s := m.Status(); !s.Active || !s.HasPendingRestore {
				t.Fatal(s)
			}
			b.active = baseline
			for i := 0; i < 2; i++ {
				s := m.Status()
				if s.Active || s.HasPendingRestore || s.LastLossReason == "" || s.DegradedReason != s.LastLossReason {
					t.Fatal(s)
				}
			}
			if len(lines) != 2 || !strings.Contains(lines[0], "active_paths=0 physical_paths=0 physical_only=false restore=deferred") ||
				!strings.Contains(lines[1], "active_paths=1 physical_paths=1 physical_only=true restore=restored") {
				t.Fatal(lines)
			}
			b.applyErr = ErrTopologyValidationFailed
			if _, err := m.Enter(t.Context(), SuperScreenEnterRequest{}); err == nil || m.Status().LastLossReason == "" {
				t.Fatal("failed entry cleared the previous loss", err)
			}
			b.applyErr = nil
			var err error
			if clearBy == "exit" {
				_, err = m.Exit(t.Context())
			} else {
				_, err = m.Enter(t.Context(), SuperScreenEnterRequest{})
			}
			if s := m.Status(); err != nil || s.LastLossReason != "" || s.DegradedReason != "" {
				t.Fatal(err, s)
			}
		})
	}
}
