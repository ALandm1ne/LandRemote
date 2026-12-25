package windisplay

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

type Manager struct {
	mu      sync.Mutex
	backend Backend
	journal Journal
}

func NewManager(journalPath string) *Manager {
	return NewManagerWithDeps(platformBackend{}, FileJournal{Path: journalPath})
}

func NewManagerWithDeps(backend Backend, journal Journal) *Manager {
	return &Manager{backend: backend, journal: journal}
}

func (m *Manager) Query() (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backend.QueryPrimary()
}

func (m *Manager) Baseline() (RestoreJournalRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.journal.Load()
}

func (m *Manager) HasPendingRestore() (bool, error) {
	_, pending, err := m.Baseline()
	return pending, err
}

func baseline(s Snapshot) RestoreJournalRecord {
	rec := RestoreJournalRecord{Target: s.Target, UserSID: s.UserSID, OriginalMode: s.CurrentMode,
		OriginalPositionX: s.PositionX, OriginalPositionY: s.PositionY, OriginalScaling: s.Scaling}
	if s.UserSID != "" && s.DPI.Supported && s.DPI.Error == "" {
		percent, rel, _, err := ResolveDPI(s.DPI, 0, false, false)
		if err == nil {
			rec.OriginalDPISupported, rec.OriginalDPIPercent, rec.OriginalDPIRel = true, percent, rel
		}
	}
	return rec
}

func (r *ApplyResult) observe(before, after Snapshot) {
	r.Snapshot, r.AppliedMode, r.AppliedDPI = after, after.CurrentMode, after.DPI
	r.ResolutionChanged = before.CurrentMode.Width != after.CurrentMode.Width || before.CurrentMode.Height != after.CurrentMode.Height
	r.RefreshChanged = before.CurrentMode.RefreshHz != after.CurrentMode.RefreshHz
	r.DPIChanged = before.DPI.Supported && after.DPI.Supported && before.DPI.CurrentPercent != after.DPI.CurrentPercent
}

func (r ApplyResult) dpiFailure(err error) (ApplyResult, error) {
	r.DegradedReason = "dpi_apply_failed"
	if errors.Is(err, ErrUnsupportedDPI) {
		r.DegradedReason = "dpi_unsupported"
	}
	r.AppliedDPI.Error = err.Error()
	if r.ResolutionChanged || r.RefreshChanged {
		return r, nil
	}
	return r, err
}

func checkUser(expected string, s Snapshot) error {
	if expected != "" && s.UserSID != expected {
		return errors.New("original console user is unavailable")
	}
	return nil
}

func (m *Manager) Apply(req ApplyRequest) (r ApplyResult, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if (req.Width == 0) != (req.Height == 0) {
		return r, fmt.Errorf("%w: supply both dimensions", ErrUnsupportedMode)
	}
	before, err := m.backend.QueryPrimary()
	if err != nil {
		return r, err
	}
	r.observe(before, before)
	mode, changeMode, err := ResolveMode(before, req.Width, req.Height, req.RefreshHz)
	if errors.Is(err, ErrUnsupportedMode) && req.AllowUnsupportedResolutionFallback {
		mode, changeMode, err = before.CurrentMode, false, nil
		r.DegradedReason = "unsupported_physical_mode"
	}
	if err != nil {
		return r, err
	}
	wantsDPI := req.DPIRecommended || req.DPIPercent != 0
	intended := req.DPIPercent
	if !changeMode {
		if !wantsDPI {
			return r, nil
		}
		var changeDPI bool
		intended, _, changeDPI, err = ResolveDPI(before.DPI, req.DPIPercent, req.DPIRecommended, req.DPIAllowNearest)
		if err != nil {
			return r.dpiFailure(err)
		}
		if !changeDPI {
			return r, nil
		}
	}

	rec, pending, err := m.journal.Load()
	if err != nil {
		return r, err
	}
	if pending {
		matched, err := m.backend.FindTarget(rec.Target)
		if err != nil {
			return r, err
		}
		if !strings.EqualFold(matched.Target.MonitorDevicePath, before.Target.MonitorDevicePath) ||
			!strings.EqualFold(matched.Target.GdiDeviceName, before.Target.GdiDeviceName) || matched.Target.TargetID != before.Target.TargetID {
			return r, fmt.Errorf("%w: pending baseline belongs to another target", ErrTargetNotFound)
		}
		if err := checkUser(rec.UserSID, before); err != nil {
			return r, err
		}
	} else {
		rec = baseline(before)
	}
	// A scale first observed after a mode change cannot serve as the
	// original user's baseline, even on a later request or after restart.
	var dpiErr error
	if wantsDPI && (!rec.OriginalDPISupported || rec.UserSID == "") {
		dpiErr = fmt.Errorf("%w: original console scale unavailable", ErrUnsupportedDPI)
		if !changeMode {
			return r.dpiFailure(dpiErr)
		}
		intended = 0
	}
	rec.IntendedMode, rec.IntendedDPIPercent = mode, intended
	if err = m.journal.Save(rec); err != nil {
		return r, err
	}
	r.BaselineCaptured = !pending

	current := before
	if changeMode {
		if err = m.backend.SetMode(before.Target, mode); err != nil {
			return r, err
		}
		current, err = m.backend.FindTarget(before.Target)
		if err != nil {
			return r, err
		}
		r.observe(before, current)
		if !sameMode(current.CurrentMode, mode) {
			return r, fmt.Errorf("display mode readback mismatch: got %+v", current.CurrentMode)
		}
	}
	if !wantsDPI {
		return r, nil
	}
	if dpiErr != nil {
		return r.dpiFailure(dpiErr)
	}
	if err = checkUser(rec.UserSID, current); err != nil {
		return r.dpiFailure(err)
	}
	percent, rel, change, err := ResolveDPI(current.DPI, req.DPIPercent, req.DPIRecommended, req.DPIAllowNearest)
	if err != nil {
		return r.dpiFailure(err)
	}
	if rec.IntendedDPIPercent != percent {
		rec.IntendedDPIPercent = percent
		if err = m.journal.Save(rec); err != nil {
			return r, err
		}
	}
	if !change {
		return r, nil
	}
	setErr := m.backend.SetDPI(current.Target, current.UserSID, percent, rel)
	after, queryErr := m.backend.FindTarget(current.Target)
	if queryErr != nil {
		return r.dpiFailure(errors.Join(setErr, queryErr))
	}
	r.observe(before, after)
	if !sameMode(after.CurrentMode, mode) {
		return r, errors.Join(setErr, errors.New("display mode changed during DPI apply"))
	}
	if err = checkUser(current.UserSID, after); err != nil {
		return r.dpiFailure(errors.Join(setErr, err))
	}
	if setErr == nil && after.DPI.Supported && after.DPI.CurrentPercent == percent {
		return r, nil
	}
	err = errors.Join(setErr, fmt.Errorf("DPI readback: wanted %d%%, observed %d%% (%s)", percent, after.DPI.CurrentPercent, after.DPI.Error))
	// A setter error can follow a real mutation. Discard a new intent only
	// after independent readback proves the entire original state survived.
	if !pending && !changeMode && after.DPI.Supported && after.DPI.CurrentPercent == before.DPI.CurrentPercent {
		if clearErr := m.journal.Clear(); clearErr != nil {
			return r, errors.Join(err, clearErr)
		}
		r.BaselineCaptured = false
	}
	return r.dpiFailure(err)
}

func (m *Manager) Restore() (RestoreResult, error) {
	return m.restore(false)
}

// RestoreKeepingBaseline verifies the original settings now but leaves
// them durable for a final Restore after a pending topology replay.
func (m *Manager) RestoreKeepingBaseline() (RestoreResult, error) {
	return m.restore(true)
}

func (m *Manager) restore(keepBaseline bool) (r RestoreResult, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, pending, err := m.journal.Load()
	r.HadPending = pending
	if err != nil || !pending {
		return r, err
	}
	// The original target may now be secondary. Resolve it independently
	// from the primary path and never reuse the previous adapter LUID.
	_, primaryErr := m.backend.QueryPrimary()
	if primaryErr != nil && !errors.Is(primaryErr, ErrTargetNotFound) {
		return r, primaryErr
	}
	s, err := m.backend.FindTarget(rec.Target)
	if err != nil {
		return r, errors.Join(err, primaryErr)
	}
	r.Snapshot = s
	modeChanged := !sameMode(s.CurrentMode, rec.OriginalMode)
	if modeChanged {
		if err = m.backend.SetMode(s.Target, rec.OriginalMode); err != nil {
			return r, err
		}
		s, err = m.backend.FindTarget(rec.Target)
		if err != nil {
			return r, err
		}
		r.Snapshot = s
	}
	r.ModeRestored = sameMode(s.CurrentMode, rec.OriginalMode)
	if !r.ModeRestored {
		return r, errors.New("original display mode failed readback")
	}
	if err = checkUser(rec.UserSID, s); err != nil {
		return r, err
	}
	dpiChanged := rec.OriginalDPISupported && (!s.DPI.Supported || s.DPI.CurrentPercent != rec.OriginalDPIPercent)
	if dpiChanged {
		percent, rel, _, err := ResolveDPI(s.DPI, rec.OriginalDPIPercent, false, false)
		if err != nil {
			return r, err
		}
		// A saved relative step denotes the original percent only when the
		// fresh recommendation is unchanged. ResolveDPI handles both cases.
		if err = m.backend.SetDPI(s.Target, s.UserSID, percent, rel); err != nil {
			return r, err
		}
		s, err = m.backend.FindTarget(rec.Target)
		if err != nil {
			return r, err
		}
		r.Snapshot = s
		r.ModeRestored = sameMode(s.CurrentMode, rec.OriginalMode)
		if err = checkUser(rec.UserSID, s); err != nil {
			return r, err
		}
	}
	r.DPIRestored = !rec.OriginalDPISupported || (s.DPI.Supported && s.DPI.CurrentPercent == rec.OriginalDPIPercent)
	if !r.DPIRestored || !r.ModeRestored {
		return r, errors.New("original display settings failed readback")
	}
	if !keepBaseline {
		if j, ok := m.journal.(interface{ checkTopologyRetired() error }); ok {
			if err = j.checkTopologyRetired(); err != nil {
				return r, err
			}
		}
		if err = m.journal.Clear(); err != nil {
			return r, err
		}
	}
	r.Restored, r.AlreadyAtBaseline = true, !modeChanged && !dpiChanged
	return r, nil
}
