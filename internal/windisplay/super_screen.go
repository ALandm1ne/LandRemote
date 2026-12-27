package windisplay

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"syscall"
	"time"
)

type SuperScreenEnterRequest struct {
	OnlyIfNoOutputs                      bool // Automatic startup must not displace a newly connected display.
	Width, Height, RefreshHz, DPIPercent uint32
	PreferredRefreshHz                   uint32 // Controller monitor observation when no explicit rate was requested.
	DPIRecommended, DPIAllowNearest      bool
}
type SuperScreenState struct {
	Supported, Active bool
	Target            VirtualTarget
	Snapshot          Snapshot
	Watchdog          WatchdogHealth
	DegradedReason    string
	LastLossReason    string
	HasPendingRestore bool
	// Enter may fail after creating an output, even if rollback succeeds.
	TopologyAttempted bool
}
type SuperScreenRestoreResult struct {
	Headless                                                    bool
	HadPending, Restored, UsedDatabaseFallback, AlreadyPhysical bool
	// An emergency fallback can light physical outputs without restoring
	// the saved topology. Only Restored confirms the complete readback.
	PhysicalActiveCount int
}

type SuperScreenManager struct {
	enumerateGPUs      func() ([]renderGPU, error)
	mu                 sync.Mutex
	provider           VirtualDisplayProvider
	topo               TopologyBackend
	journal            SuperScreenJournal
	rollback           *SuperScreenJournalRecord // Add succeeded but Save has not confirmed ownership.
	active             bool
	target             VirtualTarget
	degraded           string
	lastLossReason     string
	removedGUID        [16]byte
	nextReplay         time.Time
	stopPing           func()
	watchdog           *watchdogRun
	watchdogGeneration uint64
	log                func(string)
}

func NewSuperScreenManager(path string) *SuperScreenManager {
	return NewSuperScreenManagerWithLog(path, nil)
}
func NewSuperScreenManagerWithLog(path string, log func(string)) *SuperScreenManager {
	p := NewSudoVDAProvider()
	p.log = log
	m := NewSuperScreenManagerWithDeps(p, platformTopologyBackend{}, FileSuperScreenJournal{Path: path})
	m.log = log
	return m
}
func NewSuperScreenManagerWithDeps(p VirtualDisplayProvider, t TopologyBackend, j SuperScreenJournal) *SuperScreenManager {
	return &SuperScreenManager{provider: p, topo: t, journal: j, enumerateGPUs: enumerateRenderGPUs}
}
func (m *SuperScreenManager) HasActiveOutputs() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.topo.QueryActiveTopology()
	return t.liveOutputCount() > 0, err
}
func (m *SuperScreenManager) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.provider.Available()
}
func (m *SuperScreenManager) Active() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.active }
func (m *SuperScreenManager) HasPendingRestore() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, pending, err := m.pendingRestore()
	return pending, err
}

// A failed Save may have published the journal. Only the original record
// belongs to this rollback, even if another journal later occupies its path.
func (m *SuperScreenManager) pendingRestore() (SuperScreenJournalRecord, bool, error) {
	rec, pending, err := m.journal.Load()
	if m.rollback != nil {
		if err == nil && pending && !reflect.DeepEqual(rec, *m.rollback) {
			err = errors.New("Super Screen journal conflicts with pending rollback")
		}
		return *m.rollback, true, err
	}
	if err == nil && pending && (rec.ProviderName != m.provider.Name() || m.active && rec.VirtualTarget != m.target) {
		err = errors.New("Super Screen journal does not match provider or active target")
	}
	return rec, pending, err
}

func (m *SuperScreenManager) Status() SuperScreenState {
	m.mu.Lock()
	defer m.mu.Unlock()
	var snap Snapshot
	var err error
	if m.active {
		snap, err = m.queryVirtual(context.Background())
	}
	rec, pending, journalErr := m.pendingRestore()
	s := m.sessionState(snap)
	s.Supported, s.HasPendingRestore = m.provider.Available(), pending
	if !s.Active && pending && (journalErr == nil || m.rollback != nil) {
		s.Target = rec.VirtualTarget
	}
	if !m.active && !pending && m.lastLossReason != "" {
		s.LastLossReason = m.lastLossReason
		s.degrade(m.lastLossReason)
	} else if err != nil {
		s.degrade(err.Error())
	}
	if journalErr != nil {
		s.degrade(journalErr.Error())
	}
	return s
}

func (s *SuperScreenState) degrade(reason string) {
	if s.DegradedReason != "" {
		s.DegradedReason += "\n"
	}
	s.DegradedReason += reason
}

type WatchdogHealth struct {
	Generation                   uint64
	State                        string // disabled, unavailable or running
	Paused                       bool
	LastFailedOp, LastErrorClass string
	ConsecutiveFailures          uint64
	LastSuccess                  time.Time
}

// The manager cancels and joins a run while holding m.mu. The worker only
// touches its own generation and never needs m.mu to publish a ping result.
type watchdogRun struct {
	mu         sync.Mutex
	health     WatchdogHealth
	lastReport time.Time
	reported   bool
	log        func(string)
}

func (w *watchdogRun) snapshot() WatchdogHealth {
	if w == nil {
		return WatchdogHealth{State: "disabled"}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.health
}

func watchdogErrorClass(err error) string {
	var code syscall.Errno
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &code):
		return fmt.Sprintf("win32_%d", uint32(code))
	default:
		return "provider"
	}
}

func (w *watchdogRun) observe(op string, err error) {
	now := time.Now()
	var message string
	w.mu.Lock()
	h := &w.health
	if err != nil {
		h.LastFailedOp, h.LastErrorClass = op, watchdogErrorClass(err)
		h.ConsecutiveFailures++
		if !w.reported && now.Sub(w.lastReport) >= 30*time.Second {
			w.reported, w.lastReport = true, now
			message = fmt.Sprintf("generation=%d %s failed class=%s", h.Generation, op, h.LastErrorClass)
		}
	} else {
		if w.reported {
			w.reported = false
			message = fmt.Sprintf("generation=%d recovered after %d failures", h.Generation, h.ConsecutiveFailures)
		}
		h.LastSuccess, h.ConsecutiveFailures = now, 0
	}
	w.mu.Unlock()
	if w.log != nil && message != "" {
		w.log("display: Super Screen watchdog " + message)
	}
}

func (m *SuperScreenManager) startWatchdog(ctx context.Context) {
	m.watchdogGeneration++
	run := &watchdogRun{health: WatchdogHealth{Generation: m.watchdogGeneration, State: "disabled"}, log: m.log}
	m.watchdog = run
	provider := m.provider
	timeout, err := provider.WatchdogTimeout(ctx)
	if err != nil {
		run.health.State = "unavailable"
		run.observe("query", err)
		return
	}
	if timeout <= 0 {
		return
	}
	run.health.State = "running"
	interval := max(500*time.Millisecond, min(2*time.Second, timeout/3))
	// The session survives the caller's Enter request.
	pingCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.stopPing = func() { cancel(); <-done }
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				err := provider.Ping(pingCtx)
				if pingCtx.Err() != nil {
					return
				}
				run.observe("ping", err)
			}
		}
	}()
}
func (m *SuperScreenManager) stopWatchdog() {
	if m.stopPing != nil {
		m.stopPing()
		m.stopPing = nil
	}
	m.watchdog = nil
}

// SuspendWatchdog stops renewing a disconnected target while capture is
// still closing. Only a verified reconnect before Exit should call resume.
func (m *SuperScreenManager) SuspendWatchdog() (resume func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopPing == nil {
		return nil
	}
	target, run := m.target, m.watchdog
	m.stopWatchdog()
	paused := &watchdogRun{health: run.snapshot()}
	paused.health.Paused = true
	m.watchdog = paused
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active && m.target == target && m.watchdog == paused {
			m.startWatchdog(context.Background())
		}
	}
}

func (m *SuperScreenManager) Enter(ctx context.Context, req SuperScreenEnterRequest) (SuperScreenState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var state SuperScreenState
	if err := ctx.Err(); err != nil {
		return state, err
	}
	update := ApplyRequest{Width: req.Width, Height: req.Height, RefreshHz: req.RefreshHz, DPIPercent: req.DPIPercent, DPIRecommended: req.DPIRecommended, DPIAllowNearest: req.DPIAllowNearest}
	if m.active {
		before, err := m.queryVirtual(ctx)
		if err == nil {
			r, err := m.applyVirtual(ctx, before, update, req.PreferredRefreshHz)
			return m.sessionState(r.Snapshot), err
		}
		if m.active || !errors.Is(err, ErrTargetNotFound) {
			return m.sessionState(Snapshot{}), err
		}
		// The previous session was restored after target loss. Enter afresh.
	}
	state.Supported = m.provider.Available()
	_, pending, err := m.pendingRestore()
	state.HasPendingRestore = pending
	if err != nil {
		return state, err
	}
	if pending {
		return state, errors.New("recover pending Super Screen restoration before entering")
	}
	if !state.Supported {
		return state, ErrVirtualDisplayUnavailable
	}
	saved, err := m.topo.QueryActiveTopology()
	if err != nil {
		return state, err
	}
	var primary *TopologyPath
	for i, p := range saved.Paths {
		if p.isLivePhysical() && (primary == nil || p.IsPrimary) {
			primary = &saved.Paths[i]
			if p.IsPrimary {
				break
			}
		}
	}
	if req.OnlyIfNoOutputs && saved.liveOutputCount() != 0 {
		return state, nil
	}
	defaults := Mode{Width: 1920, Height: 1080, RefreshHz: 60}
	var render AdapterLUID
	if primary != nil {
		defaults, render = primary.Mode, primary.AdapterLUID
	} else {
		gpus, err := m.enumerateGPUs()
		if err != nil {
			return state, err
		}
		render, err = selectRenderGPU(gpus, saved)
		if err != nil {
			return state, err
		}
	}
	mode := Mode{Width: req.Width, Height: req.Height, RefreshHz: req.RefreshHz}
	if mode.Width == 0 {
		mode.Width = defaults.Width
	}
	if mode.Height == 0 {
		mode.Height = defaults.Height
	}
	if mode.RefreshHz == 0 {
		mode.RefreshHz = defaultVirtualRefresh(mode, req.PreferredRefreshHz, defaults.RefreshHz)
	}
	m.logMode("Enter", mode)
	// Keep a stable baseline even if the backend reuses its query buffer.
	saved.Paths = slices.Clone(saved.Paths)
	target, err := m.provider.Create(ctx, VirtualDisplaySpec{Width: mode.Width, Height: mode.Height, RefreshHz: mode.RefreshHz, RenderAdapter: &render})
	if err != nil {
		return state, err
	}
	state.TopologyAttempted = true
	rec := SuperScreenJournalRecord{Version: 1, ProviderName: m.provider.Name(), VirtualMonitorGUID: FormatGUID(target.MonitorGUID), VirtualTarget: target, SavedTopology: saved, Headless: primary == nil}
	m.rollback = &rec
	if err = m.journal.Save(rec); err == nil {
		m.rollback = nil
		if ctx.Err() == nil {
			m.startWatchdog(ctx)
		}
	}
	err = errors.Join(err, ctx.Err())
	if err == nil {
		err = m.topo.ApplyVirtualOnly(target, mode)
	}
	var snap Snapshot
	if err == nil {
		snap, err = m.topo.QueryVirtualTarget(target)
		if err == nil && (snap.CurrentMode.Width == 0 || snap.CurrentMode.Height == 0) {
			err = ErrVirtualDisplayNotActive
		}
	}
	if err != nil {
		// Discovery may have consumed the entire Enter deadline.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var restoreErr error
		if m.rollback != nil {
			_, restoreErr = m.restorePending(cleanup)
		} else {
			// Save succeeded. Roll back the exact target we just added, even
			// if reading the journal has since become impossible.
			_, restoreErr = m.restore(cleanup, rec)
		}
		_, state.HasPendingRestore, _ = m.pendingRestore()
		return state, errors.Join(err, restoreErr)
	}
	m.active, m.target, m.degraded = true, target, ""
	m.lastLossReason = ""
	if req.DPIPercent != 0 || req.DPIRecommended {
		r, dpiErr := m.applyDPI(ctx, snap, snap, update)
		if errors.Is(dpiErr, ErrTargetNotFound) {
			state = m.sessionState(Snapshot{})
			state.TopologyAttempted = true
			return state, dpiErr
		}
		snap, m.degraded = r.Snapshot, r.DegradedReason
	}
	return m.sessionState(snap), nil
}
func (m *SuperScreenManager) sessionState(s Snapshot) SuperScreenState {
	h := m.watchdog.snapshot()
	state := SuperScreenState{Supported: true, Active: m.active, Target: m.target, Snapshot: s, DegradedReason: m.degraded, HasPendingRestore: m.active || m.rollback != nil, Watchdog: h}
	if h.ConsecutiveFailures != 0 {
		state.degrade(fmt.Sprintf("Super Screen watchdog %s failed (%s)", h.LastFailedOp, h.LastErrorClass))
	}
	return state
}

func (m *SuperScreenManager) ApplyVirtual(ctx context.Context, req ApplyRequest) (ApplyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	before, err := m.queryVirtual(ctx)
	if err != nil {
		return ApplyResult{}, err
	}
	return m.applyVirtual(ctx, before, req, 0)
}

// A physical baseline needs physical outputs before retiring a lost target.
// A headless session can legitimately return to an empty desktop.
func (m *SuperScreenManager) reconcileLoss(ctx context.Context, err error) error {
	if !errors.Is(err, ErrTargetNotFound) {
		return err
	}
	active, queryErr := m.topo.QueryActiveTopology()
	physical := active.physicalCount()
	physicalOnly := queryErr == nil && physical > 0 && physical == len(active.Paths)
	outcome := "deferred"
	var cause error
	if m.log != nil {
		defer func() {
			// Journal errors can contain the user's home path. Preserve a
			// native error code when available without logging identifiers.
			var code syscall.Errno
			if errors.As(cause, &code) {
				outcome += fmt.Sprintf(" error_code=%d", uint32(code))
			}
			m.log(fmt.Sprintf("display: Super Screen target lost active_paths=%d physical_paths=%d physical_only=%t restore=%s", len(active.Paths), physical, physicalOnly, outcome))
		}()
	}
	if queryErr != nil {
		outcome = "topology_query_failed"
		cause = queryErr
		return errors.Join(err, queryErr)
	}
	rec, pending, loadErr := m.pendingRestore()
	if loadErr != nil {
		outcome = "journal_read_failed"
		cause = loadErr
		return errors.Join(err, loadErr)
	}
	if !pending {
		outcome = "journal_missing"
		return errors.Join(err, errors.New("active Super Screen restore journal missing"))
	}
	if !physicalOnly && (!rec.Headless || rec.sessionTarget(active) != nil) {
		return err
	}
	result, restoreErr := m.restore(context.WithoutCancel(ctx), rec)
	if restoreErr != nil {
		outcome = "failed"
		cause = restoreErr
		if result.Restored {
			outcome = "journal_clear_failed"
		}
	} else {
		outcome = fmt.Sprintf("restored fallback=%t", result.UsedDatabaseFallback)
		m.lastLossReason = "Super Screen target disappeared. Physical displays were restored."
		if rec.Headless {
			m.lastLossReason = "Super Screen target disappeared. Headless session ended."
		}
	}
	return errors.Join(err, restoreErr)
}
func (m *SuperScreenManager) queryVirtual(ctx context.Context) (Snapshot, error) {
	if !m.active {
		return Snapshot{}, ErrVirtualDisplayNotActive
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	s, err := m.topo.QueryVirtualTarget(m.target)
	return s, m.reconcileLoss(ctx, err)
}
func virtualRefreshLimit(width, height uint32) uint32 {
	if max(width, height) >= 3840 {
		return 60
	}
	return 120
}
func defaultVirtualRefresh(mode Mode, preferred, current uint32) uint32 {
	if preferred == 0 {
		preferred = current
	}
	if preferred == 0 {
		preferred = 60
	}
	return min(preferred, virtualRefreshLimit(mode.Width, mode.Height))
}
func resolveVirtualMode(s Snapshot, req ApplyRequest, preferred uint32) (Mode, bool, error) {
	if req.RefreshHz != 0 || req.Width == 0 || req.Height == 0 {
		return ResolveMode(s, req.Width, req.Height, req.RefreshHz)
	}
	limit := virtualRefreshLimit(req.Width, req.Height)
	want := defaultVirtualRefresh(Mode{Width: req.Width, Height: req.Height}, preferred, s.CurrentMode.RefreshHz)
	var hz uint32
	foundSize := false
	for _, m := range s.SupportedModes {
		if m.Width != req.Width || m.Height != req.Height {
			continue
		}
		foundSize = true
		if m.RefreshHz > 0 && m.RefreshHz <= limit && (hz == 0 || closer(m.RefreshHz, hz, want)) {
			hz = m.RefreshHz
		}
	}
	if foundSize && hz == 0 {
		return Mode{}, false, ErrUnsupportedRefreshRate
	}
	return ResolveMode(s, req.Width, req.Height, hz)
}
func (m *SuperScreenManager) logMode(operation string, mode Mode) {
	if m.log != nil {
		m.log(fmt.Sprintf("display: Super Screen %s selected %dx%d@%dHz", operation, mode.Width, mode.Height, mode.RefreshHz))
	}
}
func (m *SuperScreenManager) applyVirtual(ctx context.Context, before Snapshot, req ApplyRequest, preferred uint32) (r ApplyResult, err error) {
	r.observe(before, before)
	mode, change, err := resolveVirtualMode(before, req, preferred)
	if err != nil {
		return r, err
	}
	current := before
	if change {
		m.logMode("ApplyVirtual", mode)
		if err = m.topo.SetVirtualMode(m.target, mode); err != nil {
			// SetDisplayConfig can fail before its readback observes the restart.
			_, queryErr := m.topo.QueryVirtualTarget(m.target)
			return r, m.reconcileLoss(ctx, errors.Join(err, queryErr))
		}
		current, err = m.queryVirtual(ctx)
		if err != nil {
			return r, err
		}
		r.observe(before, current)
		if !sameMode(mode, current.CurrentMode) {
			return r, errors.New("virtual mode readback mismatch")
		}
	}
	if req.DPIPercent != 0 || req.DPIRecommended {
		r, err = m.applyDPI(ctx, before, current, req)
		m.degraded = r.DegradedReason
	}
	return r, err
}
func (m *SuperScreenManager) applyDPI(ctx context.Context, before, current Snapshot, req ApplyRequest) (r ApplyResult, err error) {
	r.observe(before, current)
	if err = checkUser(before.UserSID, current); err != nil {
		return r.dpiFailure(err)
	}
	percent, rel, change, err := ResolveDPI(current.DPI, req.DPIPercent, req.DPIRecommended, req.DPIAllowNearest)
	if err != nil {
		return r.dpiFailure(err)
	}
	if !change {
		return r, nil
	}
	setErr := m.topo.SetVirtualDPI(m.target, current.UserSID, percent, rel)
	after, err := m.queryVirtual(ctx)
	if errors.Is(err, ErrTargetNotFound) {
		return ApplyResult{}, errors.Join(err, setErr)
	}
	if err != nil {
		return r.dpiFailure(errors.Join(err, setErr))
	}
	r.observe(before, after)
	if err = checkUser(current.UserSID, after); err != nil {
		return r.dpiFailure(errors.Join(err, setErr))
	}
	if !sameMode(current.CurrentMode, after.CurrentMode) || !after.DPI.Supported || after.DPI.CurrentPercent != percent {
		return r.dpiFailure(errors.Join(setErr, fmt.Errorf("virtual display readback mismatch after applying %d%% DPI", percent)))
	}
	if setErr != nil {
		return r.dpiFailure(setErr)
	}
	return r, nil
}

func (rec SuperScreenJournalRecord) sessionTarget(active TopologySnapshot) *TopologyPath {
	v := rec.VirtualTarget
	if v.MonitorDevicePath != "" || v.AdapterLUID != (AdapterLUID{}) || v.TargetID != 0 {
		for i, p := range active.Paths {
			if p.matchesVirtual(v) {
				return &active.Paths[i]
			}
		}
	}
	return nil
}

func (rec SuperScreenJournalRecord) verifyPhysical(active TopologySnapshot, queryErr error) (int, error) {
	if queryErr != nil {
		return 0, queryErr
	}
	count := active.physicalCount()
	// A provider can expose a virtual target as an ordinary connector.
	if target := rec.sessionTarget(active); target != nil {
		if target.isLivePhysical() {
			count--
		}
		return count, errors.New("Super Screen target still active")
	}
	if rec.Headless {
		return count, nil
	}
	_, err := rec.SavedTopology.matchPhysical(active)
	return count, err
}

func (m *SuperScreenManager) removeTarget(ctx context.Context, rec SuperScreenJournalRecord) error {
	guid := rec.VirtualTarget.MonitorGUID
	if rec.ProviderName != m.provider.Name() {
		return errors.New("Super Screen target belongs to another provider")
	}
	if m.removedGUID == guid {
		return nil
	}
	err := m.provider.Remove(ctx, guid)
	// A watchdog or an earlier process may have retired the target.
	const errorNotFound = syscall.Errno(1168)
	if err != nil && !errors.Is(err, ErrTargetNotFound) && !errors.Is(err, errorNotFound) {
		return fmt.Errorf("remove Super Screen target: %w", err)
	}
	m.removedGUID = guid
	return nil
}

// Allow one immediate retry for a transient API or journal failure. A
// repeated failure can otherwise cycle a working desktop between the
// session's temporary mode and the independently restored original mode.
func (m *SuperScreenManager) delayPhysicalReplay(partial bool) {
	now := time.Now()
	if partial || !m.nextReplay.IsZero() {
		now = now.Add(30 * time.Second)
	}
	m.nextReplay = now
}

func (m *SuperScreenManager) restore(ctx context.Context, rec SuperScreenJournalRecord) (r SuperScreenRestoreResult, err error) {
	m.stopWatchdog()
	r.HadPending = true
	r.Headless = rec.Headless
	m.degraded = "Super Screen restoration pending"
	before, queryErr := m.topo.QueryActiveTopology()
	physical, mismatch := rec.verifyPhysical(before, queryErr)
	r.AlreadyPhysical = physical > 0 && physical == len(before.Paths)
	if queryErr == nil && rec.sessionTarget(before) != nil {
		// Fresh evidence of the target supersedes an earlier Remove result.
		m.removedGUID = [16]byte{}
	}
	removeErr := m.removeTarget(ctx, rec)
	if mismatch != nil || rec.Headless {
		// Keep checking for convergence without continually reconfiguring
		// a working physical desktop. Never throttle a dark/virtual desktop.
		if !rec.Headless && r.AlreadyPhysical && time.Now().Before(m.nextReplay) {
			r.PhysicalActiveCount = physical
			return r, errors.Join(removeErr, mismatch)
		}
		r.UsedDatabaseFallback, err = m.topo.RestoreTopology(rec.SavedTopology)
		if err != nil {
			fresh, readErr := m.topo.QueryActiveTopology()
			r.PhysicalActiveCount, _ = rec.verifyPhysical(fresh, readErr)
			if r.PhysicalActiveCount > 0 && r.PhysicalActiveCount == len(fresh.Paths) {
				m.delayPhysicalReplay(false)
			}
			return r, errors.Join(removeErr, err)
		}
	}
	// A final PnP notification can race even a successful backend readback.
	// Apply the same identity and layout checks to both recovery paths.
	deadline := time.Now().Add(time.Second)
	for {
		fresh, readErr := m.topo.QueryActiveTopology()
		r.PhysicalActiveCount, readErr = rec.verifyPhysical(fresh, readErr)
		if readErr == nil {
			break
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			if r.PhysicalActiveCount > 0 && r.PhysicalActiveCount == len(fresh.Paths) {
				m.active, m.target = false, VirtualTarget{}
				m.delayPhysicalReplay(true)
			}
			return r, errors.Join(removeErr, readErr, ctx.Err())
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.active, m.target = false, VirtualTarget{}
	if removeErr != nil {
		m.delayPhysicalReplay(false)
		return r, removeErr
	}
	// Recheck after convergence. A failed first save may have left no
	// journal, or a different writer may have published during recovery.
	current, published, err := m.journal.Load()
	if err == nil && published && !reflect.DeepEqual(current, rec) {
		err = errors.New("Super Screen journal changed during restoration")
	}
	if err == nil {
		r.Restored = true
		if published {
			err = m.journal.Clear()
		}
	}
	if err != nil {
		m.delayPhysicalReplay(false)
		return r, err
	}
	m.rollback = nil
	m.removedGUID, m.degraded, m.nextReplay = [16]byte{}, "", time.Time{}
	return r, nil
}
func (m *SuperScreenManager) Exit(ctx context.Context) (SuperScreenRestoreResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result, err := m.restorePending(ctx)
	if err == nil {
		m.lastLossReason = ""
	}
	return result, err
}
func (m *SuperScreenManager) restorePending(ctx context.Context) (SuperScreenRestoreResult, error) {
	m.stopWatchdog()
	rec, pending, err := m.pendingRestore()
	result := SuperScreenRestoreResult{HadPending: pending, Headless: rec.Headless}
	if err != nil {
		if m.rollback != nil {
			// The journal is uncertain. Only remove our known target and
			// retain ownership until a later retry can verify the baseline.
			m.degraded = "Super Screen restoration pending"
			err = errors.Join(err, m.removeTarget(ctx, rec))
		}
		return result, err
	}
	if pending {
		return m.restore(ctx, rec)
	}
	if m.active {
		err = errors.New("active Super Screen restore journal missing")
	}
	return result, err
}
func (m *SuperScreenManager) RecoverPending(ctx context.Context) (SuperScreenRestoreResult, error) {
	return m.Exit(ctx)
}
func (m *SuperScreenManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopWatchdog()
	var err error
	if m.rollback != nil {
		const msg = "Super Screen rollback still pending after journal save failure"
		if m.log != nil {
			m.log("display: " + msg)
		}
		err = errors.New(msg)
	}
	return errors.Join(err, m.provider.Close())
}
