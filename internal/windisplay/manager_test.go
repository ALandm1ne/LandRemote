package windisplay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func mode(w, h, hz uint32) Mode {
	return Mode{Width: w, Height: h, RefreshHz: hz, BitsPerPel: 32, Rotation: 1}
}
func scale(min, cur, max int32) DPIScaleState {
	s, err := decodeScale(min, cur, max)
	if err != nil {
		panic(err)
	}
	return s
}

func initial() Snapshot {
	current := mode(1920, 1080, 60)
	current.RefreshNum, current.RefreshDen = 60000, 1001
	return Snapshot{Target: TargetIdentity{MonitorDevicePath: "monitor-A", GdiDeviceName: "display1", TargetID: 4},
		CurrentMode: current, Scaling: 2, SupportedModes: []Mode{current, mode(1920, 1080, 75), mode(1280, 720, 50), mode(1280, 720, 70)},
		UserSID: "test-user", DPI: scale(-2, -1, 3)}
}

func TestResolveMode(t *testing.T) {
	s := initial()
	for _, tt := range []struct {
		name     string
		w, h, hz uint32
		want     Mode
		changed  bool
		err      error
	}{
		{"keep", 0, 0, 0, s.CurrentMode, false, nil},
		{"explicit current", 1920, 1080, 0, s.CurrentMode, false, nil},
		{"nearest tie high", 1280, 720, 0, mode(1280, 720, 70), true, nil},
		{"explicit rate", 1280, 720, 50, mode(1280, 720, 50), true, nil},
		{"refresh only", 0, 0, 75, mode(1920, 1080, 75), true, nil},
		{"bad resolution", 1600, 900, 0, Mode{}, false, ErrUnsupportedMode},
		{"bad refresh", 0, 0, 90, Mode{}, false, ErrUnsupportedRefreshRate},
		{"bad refresh on new size", 1280, 720, 60, Mode{}, false, ErrUnsupportedRefreshRate},
		{"partial resolution", 1920, 0, 0, Mode{}, false, ErrUnsupportedMode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := ResolveMode(s, tt.w, tt.h, tt.hz)
			if got != tt.want || changed != tt.changed || !errors.Is(err, tt.err) {
				t.Fatalf("got %+v, %t, %v", got, changed, err)
			}
		})
	}
}

func TestResolveDPI(t *testing.T) {
	s := scale(-2, -1, 6)
	for _, tt := range []struct {
		name      string
		p         uint32
		rec, near bool
		want      uint32
		rel       int32
		changed   bool
		err       error
	}{
		{"keep", 0, false, false, 125, -1, false, nil}, {"recommended", 0, true, false, 150, 0, true, nil},
		{"exact", 175, false, false, 175, 1, true, nil}, {"nearest", 168, false, true, 175, 1, true, nil},
		{"nearest tie high", 275, false, true, 300, 5, true, nil}, {"invalid", 180, false, false, 0, 0, false, ErrUnsupportedDPI},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, rel, changed, err := ResolveDPI(s, tt.p, tt.rec, tt.near)
			if p != tt.want || rel != tt.rel || changed != tt.changed || !errors.Is(err, tt.err) {
				t.Fatalf("got %d, %d, %t, %v", p, rel, changed, err)
			}
		})
	}
	for _, bad := range [][3]int32{{1, 0, 0}, {-12, 0, 1}, {-1, 0, 11}, {-2147483648, 0, 0}, {0, 0, -1}} {
		if d, err := decodeScale(bad[0], bad[1], bad[2]); !errors.Is(err, ErrUnsupportedDPI) || d.Supported || d.Error == "" {
			t.Fatalf("accepted %v", bad)
		}
	}
	for _, bad := range []DPIScaleState{{}, {Supported: true}, s} {
		bad.AvailablePercents = nil
		if _, _, _, err := ResolveDPI(bad, 125, false, false); !errors.Is(err, ErrUnsupportedDPI) {
			t.Fatal(err)
		}
	}
}

func TestDPIScaleClamping(t *testing.T) {
	for _, tc := range []struct {
		min, cur, max, effective int32
		current, recommended     uint32
		available                []uint32
	}{
		{0, -1, 6, 0, 100, 100, []uint32{100, 125, 150, 175, 200, 225, 250}},
		{-2, -3, 1, -2, 100, 150, []uint32{100, 125, 150, 175}},
		{-1, 3, 2, 2, 175, 125, []uint32{100, 125, 150, 175}},
	} {
		s, err := decodeScale(tc.min, tc.cur, tc.max)
		if err != nil || !s.Supported || s.CurrentRel != tc.effective || s.CurrentPercent != tc.current ||
			s.RecommendedPercent != tc.recommended || !slices.Equal(s.AvailablePercents, tc.available) {
			t.Fatalf("decodeScale(%d, %d, %d) = %+v, %v", tc.min, tc.cur, tc.max, s, err)
		}
		for i, percent := range tc.available {
			got, rel, change, err := ResolveDPI(s, percent, false, false)
			if err != nil || got != percent || rel != tc.min+int32(i) || change != (percent != tc.current) {
				t.Fatalf("ResolveDPI(%+v, %d) = %d, %d, %t, %v", s, percent, got, rel, change, err)
			}
		}
	}
}

func TestRefreshOnlyWithoutEnumeratedCurrentSize(t *testing.T) {
	s := initial()
	s.SupportedModes = nil
	if _, _, err := ResolveMode(s, 0, 0, 75); !errors.Is(err, ErrUnsupportedRefreshRate) {
		t.Fatal(err)
	}
}

type fakeDisplay struct {
	s                                                                             Snapshot
	path                                                                          string
	calls                                                                         []string
	adapter                                                                       int
	writes                                                                        []int
	unavailable, unsupportedAfterResize, failDPI, failMode, ignoreDPI, ignoreMode bool
}

func setup(t *testing.T) (*Manager, *fakeDisplay, FileJournal) {
	j := FileJournal{Path: filepath.Join(t.TempDir(), JournalFilename)}
	f := &fakeDisplay{s: initial(), path: j.Path, adapter: 1}
	return NewManagerWithDeps(f, j), f, j
}

func (f *fakeDisplay) QueryPrimary() (Snapshot, error) {
	f.calls = append(f.calls, "primary")
	return f.s, nil
}
func (f *fakeDisplay) FindTarget(id TargetIdentity) (Snapshot, error) {
	f.calls = append(f.calls, "find")
	if f.unavailable || id.MonitorDevicePath != f.s.Target.MonitorDevicePath {
		return Snapshot{}, ErrTargetNotFound
	}
	return f.s, nil
}
func (f *fakeDisplay) beforeWrite(id TargetIdentity) error {
	rec, p, err := (FileJournal{Path: f.path}).Load()
	if err != nil || !p || rec.Target.MonitorDevicePath != id.MonitorDevicePath {
		return fmt.Errorf("write without durable baseline: %v", err)
	}
	f.writes = append(f.writes, f.adapter)
	return nil
}
func (f *fakeDisplay) SetMode(id TargetIdentity, m Mode) error {
	f.calls = append(f.calls, "mode")
	if err := f.beforeWrite(id); err != nil {
		return err
	}
	if f.failMode {
		return errors.New("mode validation failed")
	}
	if f.ignoreMode {
		return nil
	}
	f.s.CurrentMode = m
	// Resolution changes the recommended step. The same percentage now
	// needs a different relative index.
	minRel := int32(-2)
	if m.Width == 1280 {
		minRel = 0
	}
	idx := slices.Index(scaleSteps[:], f.s.DPI.CurrentPercent)
	if idx < 0 {
		idx = 1
	}
	f.s.DPI = scale(minRel, int32(idx)+minRel, 3)
	if f.unsupportedAfterResize && m.Width == 1280 {
		f.s.DPI = DPIScaleState{Error: "driver has no -3 support"}
	}
	return nil
}
func (f *fakeDisplay) SetDPI(id TargetIdentity, sid string, p uint32, rel int32) error {
	f.calls = append(f.calls, "dpi")
	if err := f.beforeWrite(id); err != nil {
		return err
	}
	if f.failDPI {
		return errors.New("driver rejected scale")
	}
	if f.ignoreDPI {
		return nil
	}
	if sid == "" || sid != f.s.UserSID {
		return errors.New("user unavailable")
	}
	d := scale(f.s.DPI.MinRel, rel, f.s.DPI.MaxRel)
	if d.CurrentPercent != p {
		return errors.New("stale relative step")
	}
	f.s.DPI = d
	return nil
}

func assertPending(t *testing.T, j FileJournal, want bool) {
	t.Helper()
	_, p, err := j.Load()
	if err != nil || p != want {
		t.Fatalf("pending=%t, err=%v, want %t", p, err, want)
	}
}

func TestApplyAndRecoverAcrossModes(t *testing.T) {
	m, f, j := setup(t)
	before := f.s
	r, err := m.Apply(ApplyRequest{Width: 1280, Height: 720, DPIRecommended: true})
	if err != nil || !r.BaselineCaptured || !r.ResolutionChanged || !r.RefreshChanged || !r.DPIChanged || r.AppliedDPI.CurrentPercent != 100 {
		t.Fatalf("%+v %v", r, err)
	}
	if !slices.Equal(f.calls, []string{"primary", "mode", "find", "dpi", "find"}) {
		t.Fatal(f.calls)
	}
	r, err = m.Apply(ApplyRequest{RefreshHz: 50, DPIPercent: 150})
	if err != nil || r.BaselineCaptured || r.ResolutionChanged || !r.RefreshChanged {
		t.Fatalf("%+v %v", r, err)
	}
	rec, p, err := m.Baseline()
	expected := baseline(before)
	expected.IntendedMode, expected.IntendedDPIPercent = mode(1280, 720, 50), 150
	if err != nil || !p || rec != expected {
		t.Fatalf("baseline after second switch: %+v, %v", rec, err)
	}

	// The replacement adapter uses a new target ID and GDI name; only the
	// monitor path is stable. No adapter handle is persisted in the journal.
	f.adapter = 2
	f.s.Target.TargetID++
	f.s.Target.GdiDeviceName = "display2"
	f.calls = nil
	reopened := NewManagerWithDeps(f, FileJournal{Path: j.Path})
	rr, err := reopened.Restore()
	if err != nil || !rr.HadPending || !rr.Restored || !rr.ModeRestored || !rr.DPIRestored || rr.AlreadyAtBaseline {
		t.Fatalf("%+v %v", rr, err)
	}
	if !slices.Equal(f.calls, []string{"primary", "find", "mode", "find", "dpi", "find"}) || !slices.Equal(f.writes, []int{1, 1, 1, 1, 2, 2}) {
		t.Fatal(f.calls, f.writes)
	}
	if rr.Snapshot.CurrentMode != before.CurrentMode || rr.Snapshot.DPI.CurrentPercent != before.DPI.CurrentPercent {
		t.Fatal(rr.Snapshot)
	}
	assertPending(t, j, false)
	if rr, err = reopened.Restore(); err != nil || rr.HadPending {
		t.Fatalf("%+v %v", rr, err)
	}
}

func TestApplyFallbackAndNoOp(t *testing.T) {
	m, f, j := setup(t)
	req := ApplyRequest{Width: 9999, Height: 9999, AllowUnsupportedResolutionFallback: true, DPIPercent: 125}
	for _, q := range []ApplyRequest{{}, req, {Width: 1920, Height: 1080, RefreshHz: 60}} {
		r, err := m.Apply(q)
		if err != nil || r.BaselineCaptured || r.DPIChanged || r.ResolutionChanged {
			t.Fatalf("%+v %v", r, err)
		}
		if q == req && r.DegradedReason != "unsupported_physical_mode" {
			t.Fatal(r)
		}
	}
	assertPending(t, j, false)
	req.DPIPercent = 150
	r, err := m.Apply(req)
	if err != nil || r.DegradedReason != "unsupported_physical_mode" || !r.BaselineCaptured || !r.DPIChanged || r.ResolutionChanged || r.AppliedMode != initial().CurrentMode {
		t.Fatalf("%+v %v", r, err)
	}
	assertPending(t, j, true)
	if _, err = m.Apply(ApplyRequest{Width: 999, AllowUnsupportedResolutionFallback: true}); !errors.Is(err, ErrUnsupportedMode) {
		t.Fatal(err)
	}
	if _, err = m.Apply(ApplyRequest{RefreshHz: 80, AllowUnsupportedResolutionFallback: true}); !errors.Is(err, ErrUnsupportedRefreshRate) {
		t.Fatal(err)
	}
	if _, err = m.Restore(); err != nil || f.s.DPI.CurrentPercent != 125 {
		t.Fatal(err)
	}
}

func TestDegradedDPIAfterMode(t *testing.T) {
	for _, reason := range []string{"dpi_unsupported", "dpi_apply_failed"} {
		t.Run(reason, func(t *testing.T) {
			m, f, j := setup(t)
			f.unsupportedAfterResize = reason == "dpi_unsupported"
			f.failDPI = reason == "dpi_apply_failed"
			r, err := m.Apply(ApplyRequest{Width: 1280, Height: 720, DPIRecommended: true})
			if err != nil || r.DegradedReason != reason || r.AppliedDPI.Error == "" || !r.ResolutionChanged || r.Snapshot.CurrentMode.Width != 1280 {
				t.Fatalf("%+v %v", r, err)
			}
			assertPending(t, j, true)
			f.failDPI = false
			if _, err = m.Restore(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDPIRequiresRestorableBaseline(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*Snapshot)
	}{
		{"initial read failed", func(s *Snapshot) { s.DPI = DPIScaleState{Error: "GET_DPI_SCALE failed"} }},
		{"missing console user", func(s *Snapshot) { s.UserSID = "" }},
		{"inconsistent scale", func(s *Snapshot) { s.DPI.CurrentPercent = 175 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f, j := setup(t)
			tc.fail(&f.s)
			// SetMode makes the scale readable again. It can no longer tell
			// us which scale was in effect before the first mutation.
			r, err := m.Apply(ApplyRequest{Width: 1280, Height: 720, DPIPercent: 150})
			if err != nil || !r.ResolutionChanged || !r.BaselineCaptured || !f.s.DPI.Supported ||
				r.DPIChanged || r.DegradedReason != "dpi_unsupported" || r.AppliedDPI.Error == "" {
				t.Fatalf("combined apply: %+v, %v, calls %v", r, err, f.calls)
			}
			f.s.UserSID = initial().UserSID
			reopened := NewManagerWithDeps(f, j)
			for _, req := range []ApplyRequest{{DPIPercent: 150}, {DPIRecommended: true}} {
				r, err = reopened.Apply(req)
				if !errors.Is(err, ErrUnsupportedDPI) || r.DegradedReason != "dpi_unsupported" || r.DPIChanged {
					t.Fatalf("subsequent DPI apply: %+v, %v", r, err)
				}
			}
			rec, pending, err := j.Load()
			if err != nil || !pending || rec.OriginalDPISupported || rec.IntendedDPIPercent != 0 {
				t.Fatal(rec, pending, err)
			}
			restored, err := reopened.Restore()
			if err != nil || !restored.Restored || f.s.CurrentMode != initial().CurrentMode || slices.Contains(f.calls, "dpi") {
				t.Fatal(restored, err, f.calls)
			}
			assertPending(t, j, false)
			// A fresh, readable baseline can change and restore DPI again.
			original := f.s.DPI.CurrentPercent
			if r, err = reopened.Apply(ApplyRequest{DPIPercent: 200}); err != nil || !r.DPIChanged {
				t.Fatal(r, err)
			}
			if _, err = reopened.Restore(); err != nil || f.s.DPI.CurrentPercent != original {
				t.Fatal(f.s.DPI, err)
			}
			assertPending(t, j, false)
		})
	}
}

func TestDPIOnlyFailureJournal(t *testing.T) {
	m, f, j := setup(t)
	f.failDPI = true
	r, err := m.Apply(ApplyRequest{DPIPercent: 175})
	if err == nil || r.AppliedDPI.Error == "" || r.DegradedReason != "dpi_apply_failed" {
		t.Fatalf("%+v %v", r, err)
	}
	assertPending(t, j, false)
	f.failDPI = false
	if _, err = m.Apply(ApplyRequest{DPIPercent: 150}); err != nil {
		t.Fatal(err)
	}
	f.ignoreDPI = true
	if _, err = m.Apply(ApplyRequest{DPIPercent: 175}); err == nil {
		t.Fatal("missed DPI readback mismatch")
	}
	assertPending(t, j, true)
	f.s.DPI = DPIScaleState{Error: "no interactive session"}
	if _, err = m.Apply(ApplyRequest{DPIPercent: 125}); !errors.Is(err, ErrUnsupportedDPI) {
		t.Fatal(err)
	}
	assertPending(t, j, true)
}

func TestRestoreRetainsJournalForRetry(t *testing.T) {
	m, f, j := setup(t)
	if _, err := m.Apply(ApplyRequest{Width: 1280, Height: 720, DPIPercent: 150}); err != nil {
		t.Fatal(err)
	}
	f.unavailable = true
	if _, err := m.Restore(); !errors.Is(err, ErrTargetNotFound) {
		t.Fatal(err)
	}
	assertPending(t, j, true)
	f.unavailable = false
	f.ignoreMode = true
	if r, err := m.Restore(); err == nil || r.ModeRestored {
		t.Fatalf("%+v %v", r, err)
	}
	assertPending(t, j, true)
	f.ignoreMode = false
	f.s.UserSID = "someone else"
	if r, err := m.Restore(); err == nil || !r.ModeRestored || r.DPIRestored {
		t.Fatalf("%+v %v", r, err)
	}
	assertPending(t, j, true)
	f.s.UserSID = initial().UserSID
	f.ignoreDPI = true
	if _, err := m.Restore(); err == nil {
		t.Fatal("missed DPI readback mismatch")
	}
	assertPending(t, j, true)
	f.ignoreDPI = false
	if _, err := m.Restore(); err != nil {
		t.Fatal(err)
	}
	assertPending(t, j, false)
}

func TestAlreadyRestored(t *testing.T) {
	m, f, j := setup(t)
	if err := j.Save(baseline(f.s)); err != nil {
		t.Fatal(err)
	}
	r, err := m.Restore()
	if err != nil || !r.AlreadyAtBaseline || !r.Restored || len(f.writes) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	assertPending(t, j, false)
}

type failedSave struct{ Journal }

func (failedSave) Save(RestoreJournalRecord) error { return errors.New("journal write failed") }

func TestApplyRequiresDurableIntent(t *testing.T) {
	_, f, j := setup(t)
	manager := NewManagerWithDeps(f, failedSave{j})
	if _, err := manager.Apply(ApplyRequest{Width: 1280, Height: 720}); err == nil || len(f.writes) != 0 {
		t.Fatal("mode changed before saving intent", err, f.writes)
	}
	assertPending(t, j, false)
	orig := baseline(f.s)
	if err := j.Save(orig); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Apply(ApplyRequest{DPIPercent: 175}); err == nil || len(f.writes) != 0 {
		t.Fatal("DPI changed before updating intent", err, f.writes)
	}
	got, pending, err := j.Load()
	if err != nil || !pending || got != orig {
		t.Fatal(got, pending, err)
	}
}

func TestApplyDoesNotSetDPIUntilModeVerified(t *testing.T) {
	m, f, j := setup(t)
	f.ignoreMode = true
	if _, err := m.Apply(ApplyRequest{Width: 1280, Height: 720, DPIPercent: 175}); err == nil || slices.Contains(f.calls, "dpi") {
		t.Fatal("missing mode verification", err, f.calls)
	}
	assertPending(t, j, true)
	if r, err := m.Restore(); err != nil || !r.AlreadyAtBaseline {
		t.Fatal(r, err)
	}
}

func TestApplyRetainsUncertainWrite(t *testing.T) {
	m, f, j := setup(t)
	f.unavailable = true
	if _, err := m.Apply(ApplyRequest{DPIPercent: 150}); err == nil {
		t.Fatal("missing readback error")
	}
	assertPending(t, j, true)
	f.unavailable = false
	if _, err := m.Restore(); err != nil {
		t.Fatal(err)
	}
	assertPending(t, j, false)
}

func TestFileJournal(t *testing.T) {
	_, f, j := setup(t)
	assertPending(t, j, false)
	a := baseline(f.s)
	if err := j.Save(a); err != nil {
		t.Fatal(err)
	}
	a.IntendedMode = mode(1280, 720, 70)
	if err := j.Save(a); err != nil {
		t.Fatal(err)
	}
	b, p, err := j.Load()
	if err != nil || !p || a != b {
		t.Fatal(b, p, err)
	}
	files, err := os.ReadDir(filepath.Dir(j.Path))
	if err != nil || len(files) != 1 || files[0].Name() != JournalFilename {
		t.Fatal(files, err)
	}
	for _, bad := range []string{"{", "{}", "null", "{} trailing", `{"alien":true}`} {
		if err = os.WriteFile(j.Path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err = j.Load(); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		m := NewManagerWithDeps(f, j)
		if _, err = m.Apply(ApplyRequest{DPIPercent: 150}); err == nil || len(f.writes) != 0 {
			t.Fatal("corrupt journal allowed mutation")
		}
		if _, err = m.Restore(); err == nil {
			t.Fatal("corrupt journal accepted for restore")
		}
		data, err := os.ReadFile(j.Path)
		if err != nil || string(data) != bad {
			t.Fatal("corrupt journal lost")
		}
	}
	if err = j.Clear(); err != nil {
		t.Fatal(err)
	}
	if err = j.Clear(); err != nil {
		t.Fatal(err)
	}
	assertPending(t, j, false)
}
