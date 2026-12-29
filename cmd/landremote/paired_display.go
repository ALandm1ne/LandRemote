package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/rendezvous"
	"landremote/internal/rendezvous/displaywire"
	"landremote/internal/windisplay"
)

const displayChannelLabel = displaywire.ChannelLabel
const maxDisplayMessage = displaywire.MaxMessage

// The manager and clean-close opt-out must address the same pinned state
// directory, including when the CLI uses the default or a directory junction.
func (store *localPeerStore) displayJournal() windisplay.FileJournal {
	if store.path == "" {
		return windisplay.FileJournal{}
	}
	return windisplay.FileJournal{Path: filepath.Join(filepath.Dir(store.path), windisplay.JournalFilename)}
}

type superScreenController interface {
	HasActiveOutputs() (bool, error)
	Available() bool
	Active() bool
	HasPendingRestore() (bool, error)
	Status() windisplay.SuperScreenState
	Enter(context.Context, windisplay.SuperScreenEnterRequest) (windisplay.SuperScreenState, error)
	ApplyVirtual(context.Context, windisplay.ApplyRequest) (windisplay.ApplyResult, error)
	Exit(context.Context) (windisplay.SuperScreenRestoreResult, error)
	RecoverPending(context.Context) (windisplay.SuperScreenRestoreResult, error)
	Close() error
}

func (store *localPeerStore) superScreenJournalPath() string {
	if store.path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(store.path), windisplay.SuperScreenJournalFilename)
}

type displayWireMode = displaywire.Mode
type displayWireDPI = displaywire.DPI
type displayWireState = displaywire.State
type displayWireSuperScreen = displaywire.SuperScreen
type displayWireApply = displaywire.Apply
type displayWireResult = displaywire.Result
type displayWireMessage = displaywire.Message

func sendDisplay(d *webrtc.DataChannel, m displayWireMessage) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > maxDisplayMessage {
		return errors.New("display message exceeds 64 KiB")
	}
	return d.Send(b)
}

// Messages may arrive before reciprocal path verification. Only the verified
// epoch worker consumes them, and closing that epoch abandons the queue.
type displayChannel struct {
	claimed  atomic.Bool
	open     chan *webrtc.DataChannel
	messages chan displayWireMessage
}

func newDisplayChannel() *displayChannel {
	return &displayChannel{open: make(chan *webrtc.DataChannel, 1), messages: make(chan displayWireMessage, 4)}
}
func (c *displayChannel) bind(ctx context.Context, d *webrtc.DataChannel) bool {
	if d.Label() != displayChannelLabel || !d.Ordered() || d.MaxRetransmits() != nil || d.MaxPacketLifeTime() != nil || !c.claimed.CompareAndSwap(false, true) {
		return false
	}
	d.OnOpen(func() { c.open <- d })
	d.OnMessage(func(raw webrtc.DataChannelMessage) {
		var m displayWireMessage
		if len(raw.Data) > maxDisplayMessage || json.Unmarshal(raw.Data, &m) != nil || len(m.RequestID) > 128 {
			return
		}
		select {
		case c.messages <- m:
		case <-ctx.Done():
		}
	})
	return true
}
func (c *displayChannel) run(ctx context.Context, transport *webrtc.SCTPTransport, ep endpoint, peerIP netip.Addr, path videoPath, opened func(*webrtc.DataChannel), handle func(*webrtc.DataChannel, displayWireMessage)) {
	var d *webrtc.DataChannel
	select {
	case <-ctx.Done():
		return
	case d = <-c.open:
	}
	if d.Transport() == nil || d.Transport() != transport {
		_ = d.Close()
		return
	}
	obs, err := observeTransport(transport.Transport(), ep, peerIP)
	if err != nil || obs.video() != path {
		_ = d.Close()
		return
	}
	if opened != nil {
		opened(d)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-c.messages:
			if ctx.Err() == nil {
				handle(d, msg)
			}
		}
	}
}

// mu serializes requests, recovery and teardown. Acquire it before host.mu.
// Capture and input callbacks never take the display lock.
type hostDisplaySession struct {
	mu                     sync.Mutex
	startup                chan struct{}
	startupOpened          chan struct{}
	startupRequested       bool
	host                   *pairedHostInput
	superScreen            superScreenController
	onBeforeTopologyChange func()
	manager                *windisplay.Manager
	journal                windisplay.FileJournal
	log                    func(string)
	reportedSuperActive    bool
	reportedSuperError     string
	loggedSuperLoss        bool
	nextSuperCheck         time.Time
	recovery               superScreenRecovery
	keepOnCleanClose       bool
	ownsBaseline           bool
	pending                *displayWireMessage
	lastResult             displayWireMessage // replay the last acknowledgement across a lost epoch
	waiting                bool
	dc                     *webrtc.DataChannel
	epoch                  *input.Host
	bound                  *atomic.Bool
}

const superScreenTimeout = 15 * time.Second

func restoreHostSuperScreen(mgr superScreenController, log func(string)) error {
	s := hostDisplaySession{superScreen: mgr, log: log}
	return s.exitSuperScreenLocked("idle")
}

const (
	captureReleaseTimeout = 1500 * time.Millisecond
	superScreenRetryDelay = 250 * time.Millisecond
)

// The host policy tick drives retries under s.mu. The session reservation
// timer stays independent and no worker can outlive the display session.
type superScreenRecovery struct {
	reason, stage  string
	next           time.Time
	backoff        time.Duration
	captureDone    <-chan struct{}
	resumeCapture  func(bool)
	resumeWatchdog func()
}

func (s *hostDisplaySession) clearRecovery(reconnected bool) {
	r := s.recovery
	s.recovery = superScreenRecovery{}
	if r.resumeCapture != nil {
		r.resumeCapture(false)
	}
	if reconnected && r.resumeWatchdog != nil {
		r.resumeWatchdog()
	}
}

// activateEpoch installs the verified input path before the display
// channel opens. A new path can arrive while we wait for capture to close.
func (s *hostDisplaySession) controllerAttached() bool {
	if s.host == nil {
		return false
	}
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	return s.host.active != nil && !s.host.revoked
}

var errCaptureRelease = errors.New("timed out waiting for desktop capture to close")

// The caller owns the resume callback under s.mu. On disconnect timeout
// keep the gate closed so runDesktopCapture cannot immediately reacquire
// the same output between the eventual native close and our next attempt.
func (s *hostDisplaySession) beforeTopologyChange(holdOnTimeout bool) (func(aborted bool), error) {
	if s.recovery.resumeCapture != nil {
		select {
		case <-s.recovery.captureDone:
			resume := s.recovery.resumeCapture
			s.recovery.resumeCapture, s.recovery.captureDone = nil, nil
			return resume, nil
		default:
			return nil, errCaptureRelease
		}
	}
	h := s.host
	if h == nil {
		if s.onBeforeTopologyChange != nil {
			s.onBeforeTopologyChange()
		}
		return func(bool) {}, nil
	}

	h.mu.Lock()
	savedHasRect, savedPaused := h.hasRect, h.access.capturePaused
	h.topologySwitching = make(chan struct{})
	if h.scope.Display {
		h.beginMobileSwitchLocked()
	}
	if s.onBeforeTopologyChange != nil {
		s.onBeforeTopologyChange()
	} else {
		h.invalidateCaptureLocked()
	}
	revision := h.access.state.Revision
	done := h.captureDone
	if done != nil {
		h.captureCancel()
	}
	dc, notify := s.dc, s.active(h)
	h.mu.Unlock()

	if notify {
		s.send(displayWireMessage{Type: "display_switching"})
	}
	resume := func(aborted bool) {
		h.mu.Lock()
		if h.scope.Display && notify && s.dc == dc {
			// Publish the next capture revisions before reopening the gate.
			// A failed request also needs a fresh presentation and input grant.
			msg := displayWireMessage{Type: "display_resuming",
				SourceRevision: h.geometry.SourceRevision + 1, DisplayRevision: h.geometry.DisplayRevision + 1}
			h.mu.Unlock()
			s.send(msg)
			h.mu.Lock()
		}
		h.observeLocked()
		close(h.topologySwitching)
		h.topologySwitching = nil
		if aborted && !h.scope.Display && !h.revoked && !h.access.peerLost && revision == h.access.state.Revision {
			h.hasRect, h.access.capturePaused = savedHasRect, savedPaused
			h.invalidateLocked()
			h.installGrantLocked()
		}
		h.mu.Unlock()
		if !h.scope.Display && notify && s.dc == dc {
			s.send(displayWireMessage{Type: "display_resuming"})
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(captureReleaseTimeout):
			if holdOnTimeout {
				s.recovery.resumeCapture, s.recovery.captureDone = resume, done
				if mgr, ok := s.superScreen.(interface{ SuspendWatchdog() func() }); ok {
					s.recovery.resumeWatchdog = mgr.SuspendWatchdog()
				}
			} else {
				resume(false)
			}
			return nil, errCaptureRelease
		}
	}
	// A quarantined native slot cannot be re-used for a new layout. It
	// must not strand the machine on a virtual output after disconnect.
	if h.scope.Display && !h.mobileSwitchDrained() && s.controllerAttached() {
		resume(false)
		return nil, errCaptureRelease
	}
	return resume, nil
}

func confirmedSuperScreenExit(r windisplay.SuperScreenRestoreResult) error {
	if !r.Restored || (!r.Headless && r.PhysicalActiveCount < 1) {
		return errors.New("Super Screen exit did not confirm the saved physical topology")
	}
	return nil
}

func (s *hostDisplaySession) exitSuperScreenLocked(reason string) (err error) {
	mgr := s.superScreen
	if mgr == nil {
		return nil
	}
	disconnected := reason == "controller_lost"
	if disconnected && s.controllerAttached() {
		s.clearRecovery(true)
		return nil
	}
	stage := "journal"
	defer func() {
		if err == nil {
			s.clearRecovery(false)
			return
		}
		s.log("display: Super Screen restore (" + stage + "): " + err.Error())
		if disconnected || reason == "retry" || reason == "revoke" {
			r := &s.recovery
			r.reason, r.stage = reason, stage
			r.backoff = min(4*time.Second, max(superScreenRetryDelay, 2*r.backoff))
			r.next = time.Now().Add(r.backoff)
		}
	}()
	pending, err := mgr.HasPendingRestore()
	restore := mgr.Active() || pending
	if restore {
		s.log("display: exiting Super Screen (" + reason + ")")
		stage = "capture release"
		resume, pauseErr := s.beforeTopologyChange(disconnected || reason == "revoke")
		if pauseErr != nil {
			return errors.Join(err, pauseErr)
		}
		defer resume(false)
		if disconnected && s.controllerAttached() {
			s.clearRecovery(true)
			return nil
		}
	}
	if restore || reason == "display_super_screen_set" || reason == "display_restore" {
		stage = "topology"
		s.recovery.resumeWatchdog = nil
		ctx, cancel := context.WithTimeout(context.Background(), superScreenTimeout)
		defer cancel()
		result, exitErr := mgr.Exit(ctx)
		err = errors.Join(err, exitErr)
		if result.Restored && exitErr != nil {
			stage = "journal clear"
		}
		if err == nil && (restore || result.HadPending) {
			stage = "readback"
			err = confirmedSuperScreenExit(result)
		}
		if err == nil && restore {
			s.log("display: restored Super Screen topology")
		}
	}
	return err
}

func restoreHostDisplay(manager *windisplay.Manager, desktop string, log func(string)) error {
	s := hostDisplaySession{manager: manager, log: log}
	return s.restorePhysical(desktop)
}

func (s *hostDisplaySession) restorePhysical(desktop string) error {
	if s.manager == nil {
		if s.ownsBaseline {
			return errors.New("physical display manager unavailable")
		}
		return nil
	}
	pending, err := s.manager.HasPendingRestore()
	if err == nil && !pending && s.ownsBaseline {
		err = errors.New("physical display restore journal missing")
	}
	if err == nil && pending {
		if desktop != hostOrdinaryDesktop {
			s.log("display restore deferred until unlock")
			return errors.New("display restore deferred until unlock")
		}
		// A pending topology can replay the temporary physical mode. Restore
		// the user's settings independently, but leave their intent durable.
		retain := false
		if s.superScreen != nil {
			pending, readErr := s.superScreen.HasPendingRestore()
			retain = pending || readErr != nil || s.superScreen.Active()
		}
		var result windisplay.RestoreResult
		if retain {
			result, err = s.manager.RestoreKeepingBaseline()
		} else {
			result, err = s.manager.Restore()
		}
		if err == nil && (!result.Restored || !result.ModeRestored || !result.DPIRestored) {
			err = errors.New("physical display settings were not verified")
		}
		if err == nil && !retain {
			s.ownsBaseline = false
			s.log("display: restored host settings")
		}
	}
	if err != nil {
		s.log("display restore: " + err.Error())
	}
	return err
}

// DisplayCleanupResult keeps failures independent so a failed topology change
// never suppresses a physical mode/DPI restore attempt.
type DisplayCleanupResult struct {
	SuperScreenErr error
	PhysicalErr    error
	Pending        bool
	PhysicalKept   bool // explicit opt-out on a clean peer close only
}

func (r DisplayCleanupResult) Err() error {
	return errors.Join(r.SuperScreenErr, r.PhysicalErr)
}

// Check both journals even on an idle host. A prior disconnect may have left
// restoration pending until unlock, and a journal read failure is not success.
func verifyDisplayCleanup(super superScreenController, manager *windisplay.Manager) DisplayCleanupResult {
	var r DisplayCleanupResult
	if super != nil {
		r.Pending, r.SuperScreenErr = super.HasPendingRestore()
		if super.Active() || r.Pending {
			r.SuperScreenErr = errors.Join(r.SuperScreenErr, errors.New("Super Screen restoration incomplete"))
		}
	}
	if manager != nil {
		pending, err := manager.HasPendingRestore()
		r.PhysicalErr = err
		if pending {
			r.Pending = true
			// A verified physical baseline is deliberately retained while
			// topology recovery is outstanding. Report actual errors separately.
			if r.SuperScreenErr == nil {
				r.PhysicalErr = errors.Join(err, errors.New("physical display restoration pending"))
			}
		}
	}
	return r
}

func (s *hostDisplaySession) revoke(desktop string) {
	s.pending = nil
	s.keepOnCleanClose = false
	// Inherit any capture gate from disconnect recovery. Revocation must
	// still finish the restore if another transport becomes available.
	_ = s.exitSuperScreenLocked("revoke")
	_ = s.restorePhysical(desktop)
}

func (s *hostDisplaySession) finish(reason, desktop string) DisplayCleanupResult {
	s.clearRecovery(false)
	s.pending = nil
	start := time.Now()
	superErr := s.exitSuperScreenLocked(reason)
	// Host shutdown has no subsequent policy tick. Retry a fast failure
	// once without starting another full round after a long native timeout.
	if reason == "host_exit" && superErr != nil && time.Since(start) < time.Second {
		pending, _ := s.superScreen.HasPendingRestore()
		if (pending || s.superScreen.Active()) && time.Since(start) < time.Second {
			time.Sleep(superScreenRetryDelay)
			superErr = s.exitSuperScreenLocked(reason)
		}
	}
	keep := reason == "peer_bye_"+rendezvous.ByeLocalClose && s.keepOnCleanClose && s.ownsBaseline
	var physicalErr error
	if keep {
		// The state-dir journal is an outstanding restoration intent. Retire it
		// before the idle retry or subsequent host startup can consume it.
		if physicalErr = s.journal.Clear(); physicalErr != nil {
			s.log("display keep on clean close: " + physicalErr.Error())
		} else {
			s.ownsBaseline = false
		}
	} else {
		physicalErr = s.restorePhysical(desktop)
	}
	s.keepOnCleanClose = false
	r := verifyDisplayCleanup(s.superScreen, s.manager)
	r.SuperScreenErr = errors.Join(superErr, r.SuperScreenErr)
	r.PhysicalErr = errors.Join(physicalErr, r.PhysicalErr)
	r.PhysicalKept = keep && r.PhysicalErr == nil
	return r
}

func (s *hostDisplaySession) state(desktop string) *displayWireState {
	state := &displayWireState{HasBaseline: s.ownsBaseline, PendingUnlock: desktop != hostOrdinaryDesktop}
	var snap windisplay.Snapshot
	if s.superScreen != nil {
		status := s.superScreen.Status()
		s.reportedSuperActive, s.reportedSuperError = status.Active, status.DegradedReason
		if status.LastLossReason != "" && !s.loggedSuperLoss && s.log != nil {
			s.log("display: " + status.LastLossReason)
		}
		s.loggedSuperLoss = status.LastLossReason != ""
		state.SuperScreenSupported, state.SuperScreenActive, state.SuperScreenPendingRestore, state.SuperScreenError = status.Supported, status.Active, status.HasPendingRestore, status.DegradedReason
		snap = status.Snapshot
	}
	if !state.SuperScreenActive {
		pending, err := s.manager.HasPendingRestore()
		state.HasBaseline = pending
		if err != nil {
			s.log("display journal: " + err.Error())
		}
		if !state.PendingUnlock {
			snap, err = s.manager.Query()
			if err != nil {
				state.DPI.Error = err.Error()
				return state
			}
		}
	}
	if state.PendingUnlock {
		return state
	}
	m, dpi := snap.CurrentMode, snap.DPI
	state.CurrentMode = displayWireMode{Width: m.Width, Height: m.Height, RefreshHz: m.RefreshHz}
	state.Resolutions = snap.Resolutions
	state.DPI = displayWireDPI{Supported: dpi.Supported, CurrentPercent: dpi.CurrentPercent,
		RecommendedPercent: dpi.RecommendedPercent, AvailablePercents: dpi.AvailablePercents, Error: dpi.Error}
	return state
}
func (s *hostDisplaySession) send(m displayWireMessage) {
	if err := sendDisplay(s.dc, m); err != nil {
		s.log("display send: " + err.Error())
	}
}
func (s *hostDisplaySession) active(h *pairedHostInput) bool {
	return s.dc != nil && h.matchesEpochLocked(s.epoch) && s.bound.Load() && s.dc.ReadyState() == webrtc.DataChannelStateOpen
}
func (s *hostDisplaySession) authorized(h *pairedHostInput) bool {
	a := &h.access
	if h.scope.OrdinaryOnly {
		return h.scope.Display && h.mobileAuthorizedLocked() && h.mobile != nil && h.mobile.route() &&
			(h.mobileDisplay.paused || !h.mobile.execution.Closed())
	}
	return !h.revoked && !a.peerLost && a.instance != "" && a.state.Grant.Binding.Session == a.instance && a.state.Grant.OrdinaryInput
}
func (s *hostDisplaySession) opened(h *pairedHostInput, ih *input.Host, bound *atomic.Bool, dc *webrtc.DataChannel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch, s.bound, s.dc = ih, bound, dc
	desktop, active, authorized := s.observe(h)
	if !active || !authorized {
		return
	}
	if s.recovery.reason == "controller_lost" {
		s.clearRecovery(true)
	}
	s.waiting = desktop != hostOrdinaryDesktop
	state := s.state(desktop)
	first := !h.scope.OrdinaryOnly && s.startupOpened != nil
	if first {
		select {
		case <-s.startupOpened:
			first = false
		default:
			close(s.startupOpened)
		}
	}
	s.send(displayWireMessage{Type: "display_state", State: state, StartupPending: first})
}
func (s *hostDisplaySession) observe(h *pairedHostInput) (desktop string, active, authorized bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	desktop = h.observeLocked()
	return desktop, s.active(h), s.authorized(h)
}
func (s *hostDisplaySession) handle(h *pairedHostInput, dc *webrtc.DataChannel, msg displayWireMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dc != dc {
		return
	}
	if msg.Type == "display_ready" {
		s.signalStartup(false)
		return
	}
	if msg.RequestID == "" {
		return
	}
	if msg.Type != "display_restore" && (msg.Type != "display_apply" || msg.Apply == nil) && (msg.Type != "display_super_screen_set" || msg.SuperScreen == nil) {
		return
	}
	desktop, active, authorized := s.observe(h)
	if !active {
		return
	}
	if !authorized {
		s.send(displayWireMessage{Type: "display_result", RequestID: msg.RequestID, Result: &displayWireResult{Error: "control revoked"}})
		return
	}
	if s.lastResult.RequestID == msg.RequestID {
		s.send(s.lastResult)
		return
	}
	if h.scope.OrdinaryOnly && !validMobileDisplayRequest(msg, s.superScreen != nil && s.superScreen.Active()) {
		s.send(displayWireMessage{Type: "display_result", RequestID: msg.RequestID, Result: &displayWireResult{Error: "invalid mobile display request"}})
		return
	}
	s.execute(msg, desktop)
	s.signalStartup(msg.Type != "display_apply")
}

// The mobile capability covers only Super Screen. It cannot change physical
// modes, defer work across a lock, or opt out of disconnect restoration.
func validMobileDisplayRequest(m displayWireMessage, virtual bool) bool {
	if m.State != nil || m.Result != nil || m.StartupPending || m.SourceRevision != 0 || m.DisplayRevision != 0 {
		return false
	}
	switch m.Type {
	case "display_restore":
		return m.Apply == nil && m.SuperScreen == nil
	case "display_super_screen_set":
		a := m.SuperScreen
		if a == nil || m.Apply != nil {
			return false
		}
		if !a.Enabled {
			return *a == (displayWireSuperScreen{})
		}
		return !virtual && a.RefreshHz == 0 && a.PreferredRefreshHz == 0 && !a.DPIAllowNearest &&
			a.DPIRecommended == (a.DPIPercent == 0) && displaywire.ValidMobileDisplayMode(a.Width, a.Height, a.DPIPercent)
	case "display_apply":
		a := m.Apply
		return virtual && a != nil && m.SuperScreen == nil && a.RefreshHz == 0 && !a.DPIAllowNearest &&
			!a.AllowUnsupportedResolutionFallback && a.DPIByResolution == nil && a.RestoreOnDisconnect == nil &&
			a.DPIRecommended == (a.DPIPercent == 0) && displaywire.ValidMobileDisplayMode(a.Width, a.Height, a.DPIPercent)
	}
	return false
}

// A virtual target can report a successful mode change with a degraded
// scale. Keep the actual readback in the reply but do not confirm or save
// a mobile preference that Windows could not apply.
func verifyMobileDisplay(m displayWireMessage, state *displayWireState) error {
	var width, height, dpi uint32
	switch {
	case m.Apply != nil:
		width, height, dpi = m.Apply.Width, m.Apply.Height, m.Apply.DPIPercent
	case m.SuperScreen != nil && m.SuperScreen.Enabled:
		width, height, dpi = m.SuperScreen.Width, m.SuperScreen.Height, m.SuperScreen.DPIPercent
	default:
		if state.SuperScreenActive || state.SuperScreenPendingRestore {
			return errors.New("Super Screen restoration incomplete")
		}
		return nil
	}
	if !state.SuperScreenActive || state.CurrentMode.Width != width || state.CurrentMode.Height != height {
		return errors.New("Super Screen mode readback mismatch")
	}
	if dpi == 0 {
		dpi = state.DPI.RecommendedPercent
	}
	if !state.DPI.Supported || dpi == 0 || state.DPI.CurrentPercent != dpi {
		return windisplay.ErrUnsupportedDPI
	}
	return nil
}

func (s *hostDisplaySession) apply(a displayWireApply) (windisplay.ApplyResult, error) {
	// Reconcile any previous owner's journal before capturing a new baseline.
	virtual := s.superScreen != nil && s.superScreen.Active()
	mobile := s.host != nil && s.host.scope.OrdinaryOnly
	if mobile {
		if !virtual {
			return windisplay.ApplyResult{}, windisplay.ErrVirtualDisplayNotActive
		}
		resume, err := s.beforeTopologyChange(false)
		if err != nil {
			return windisplay.ApplyResult{}, err
		}
		defer resume(false)
		if err = s.checkDisplayController(); err != nil {
			return windisplay.ApplyResult{}, err
		}
	}
	if !virtual && s.superScreen != nil {
		if pending, err := s.superScreen.HasPendingRestore(); err != nil || pending {
			return windisplay.ApplyResult{}, errors.New("Super Screen restoration incomplete")
		}
	}
	if !virtual && !s.ownsBaseline {
		if err := restoreHostDisplay(s.manager, hostOrdinaryDesktop, s.log); err != nil {
			return windisplay.ApplyResult{}, err
		}
	}
	if len(a.DPIByResolution) > 0 {
		var snap windisplay.Snapshot
		var err error
		if virtual {
			snap = s.superScreen.Status().Snapshot
		} else {
			snap, err = s.manager.Query()
		}
		if err != nil {
			return windisplay.ApplyResult{}, err
		}
		w, h := effectiveDisplayDimensions(a, snap.CurrentMode.Width, snap.CurrentMode.Height, snap.Resolutions)
		if percent, ok := a.DPIByResolution[resolutionKey(w, h)]; ok {
			a.DPIPercent = percent
		}
	}
	req := windisplay.ApplyRequest{
		Width: a.Width, Height: a.Height, RefreshHz: a.RefreshHz, DPIPercent: a.DPIPercent,
		DPIRecommended: a.DPIRecommended, DPIAllowNearest: a.DPIAllowNearest,
		AllowUnsupportedResolutionFallback: a.AllowUnsupportedResolutionFallback,
	}
	if virtual {
		ctx, cancel := context.WithTimeout(context.Background(), superScreenTimeout)
		defer cancel()
		result, err := s.superScreen.ApplyVirtual(ctx, req)
		if mobile && errors.Is(err, windisplay.ErrUnsupportedMode) {
			result, err = s.replaceVirtualMode(ctx, req, result.Snapshot)
		}
		s.logSuperMode("ApplyVirtual", req.Width, req.Height, req.RefreshHz, result.Snapshot.CurrentMode, err)
		return result, err
	}
	result, err := s.manager.Apply(req)
	s.ownsBaseline = s.ownsBaseline || result.BaselineCaptured
	return result, err
}

// A rotated or inset mobile mode may be absent from this virtual target's
// advertised modes. While capture is still gated, restore and verify the old
// baseline before asking SudoVDA for a target with the exact requested size.
func (s *hostDisplaySession) replaceVirtualMode(ctx context.Context, req windisplay.ApplyRequest, before windisplay.Snapshot) (windisplay.ApplyResult, error) {
	var result windisplay.ApplyResult
	exit, err := s.superScreen.Exit(ctx)
	if err != nil {
		return result, err
	}
	if err = confirmedSuperScreenExit(exit); err != nil {
		return result, err
	}
	if err = s.checkDisplayController(); err != nil {
		return result, err
	}
	status, err := s.superScreen.Enter(ctx, windisplay.SuperScreenEnterRequest{
		Width: req.Width, Height: req.Height, DPIPercent: req.DPIPercent, DPIRecommended: req.DPIRecommended,
	})
	if err != nil {
		return result, err
	}
	snap := status.Snapshot
	return windisplay.ApplyResult{
		Snapshot: snap, AppliedMode: snap.CurrentMode, AppliedDPI: snap.DPI,
		ResolutionChanged: before.CurrentMode.Width != snap.CurrentMode.Width || before.CurrentMode.Height != snap.CurrentMode.Height,
		RefreshChanged:    before.CurrentMode.RefreshHz != snap.CurrentMode.RefreshHz,
		DPIChanged:        before.DPI.Supported && snap.DPI.Supported && before.DPI.CurrentPercent != snap.DPI.CurrentPercent,
		DegradedReason:    status.DegradedReason,
	}, nil
}

func (s *hostDisplaySession) logSuperMode(operation string, w, h, hz uint32, observed windisplay.Mode, err error) {
	line := fmt.Sprintf("display: Super Screen %s requested %dx%d@%dHz", operation, w, h, hz)
	if err != nil {
		// Journal failures may contain the full per-user state directory.
		var pathErr *os.PathError
		var linkErr *os.LinkError
		switch {
		case errors.As(err, &pathErr):
			err = fmt.Errorf("%s display journal: %w", pathErr.Op, pathErr.Err)
		case errors.As(err, &linkErr):
			err = fmt.Errorf("%s display journal: %w", linkErr.Op, linkErr.Err)
		}
		line += " failed: " + err.Error()
	} else {
		line += fmt.Sprintf(" observed %dx%d@%dHz", observed.Width, observed.Height, observed.RefreshHz)
	}
	s.log(line)
}

func (s *hostDisplaySession) execute(msg displayWireMessage, desktop string) {
	var r displayWireResult
	var err error
	s.pending = nil
	virtual := s.superScreen != nil && s.superScreen.Active()
	deferRequest := func() {
		s.pending = &msg
		s.waiting = true
		r.Deferred = true
	}
	switch msg.Type {
	case "display_super_screen_set":
		a := msg.SuperScreen
		var enteredMode windisplay.Mode
		switch {
		case s.superScreen == nil:
			err = errors.New("host super screen unavailable")
		case a.Enabled && !virtual && !s.superScreen.Available():
			err = windisplay.ErrVirtualDisplayUnavailable
		case a.Enabled && desktop != hostOrdinaryDesktop:
			deferRequest()
		case !a.Enabled:
			err = s.exitSuperScreenLocked("display_super_screen_set")
		default:
			var status windisplay.SuperScreenState
			status, err = s.enterSuperScreen(context.Background(), windisplay.SuperScreenEnterRequest{PreferredRefreshHz: a.PreferredRefreshHz, Width: a.Width, Height: a.Height, RefreshHz: a.RefreshHz, DPIPercent: a.DPIPercent, DPIRecommended: a.DPIRecommended, DPIAllowNearest: a.DPIAllowNearest})
			enteredMode = status.Snapshot.CurrentMode
			r.DegradedReason = status.DegradedReason
		}
		if a.Enabled && !r.Deferred {
			s.logSuperMode("Enter", a.Width, a.Height, a.RefreshHz, enteredMode, err)
		}
	case "display_restore":
		s.keepOnCleanClose = false
		err = s.exitSuperScreenLocked("display_restore")
		if desktop != hostOrdinaryDesktop {
			deferRequest()
		} else if s.host == nil || !s.host.scope.OrdinaryOnly {
			err = errors.Join(err, s.restorePhysical(desktop))
			// A pending restore now belongs to the host's periodic recovery.
			s.ownsBaseline = false
		}
	case "display_apply":
		a := msg.Apply
		if !virtual {
			s.keepOnCleanClose = a.RestoreOnDisconnect != nil && !*a.RestoreOnDisconnect
		}
		if desktop != hostOrdinaryDesktop {
			deferRequest()
		} else {
			var result windisplay.ApplyResult
			result, err = s.apply(*a)
			r.ResolutionChanged, r.RefreshChanged, r.DPIChanged = result.ResolutionChanged, result.RefreshChanged, result.DPIChanged
			r.DegradedReason = result.DegradedReason
		}
	}
	if s.host != nil {
		var active, authorized bool
		desktop, active, authorized = s.observe(s.host)
		if !active || !authorized {
			if active {
				s.send(displayWireMessage{Type: "display_result", RequestID: msg.RequestID, Result: &displayWireResult{Error: "control revoked"}})
			}
			return
		}
	}
	r.State = s.state(desktop)
	r.SuperScreenActive = r.State.SuperScreenActive
	r.SuperScreenChanged = virtual != r.SuperScreenActive
	if err == nil && s.host != nil && s.host.scope.Display {
		err = verifyMobileDisplay(msg, r.State)
	}
	r.OK = err == nil
	if err != nil {
		r.Error = err.Error()
	}
	s.lastResult = displayWireMessage{Type: "display_result", RequestID: msg.RequestID, Result: &r}
	s.send(s.lastResult)
	if !r.Deferred {
		s.send(displayWireMessage{Type: "display_state", State: r.State})
	}
}
func (s *hostDisplaySession) syncDesktop(h *pairedHostInput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h.mu.Lock()
	desktop, revoked, attached := h.access.lastDesktop, h.revoked, h.active != nil
	report := s.reportedSuperActive && s.active(h) && s.authorized(h)
	h.mu.Unlock()
	if revoked {
		if s.recovery.reason != "revoke" || !time.Now().Before(s.recovery.next) {
			s.revoke(desktop)
		}
		return
	}
	if attached && s.recovery.reason == "controller_lost" {
		s.clearRecovery(true)
	}
	// refreshAccess just sampled the console. Capture readiness can lag the
	// actual unlock, and an interrupted previous session may still own a journal.
	if s.superScreen != nil && (s.recovery.reason == "controller_lost" || !s.superScreen.Active()) {
		reason := s.recovery.reason
		if reason == "" {
			reason = "retry"
		}
		if time.Now().Before(s.recovery.next) || s.exitSuperScreenLocked(reason) != nil {
			return
		}
	}
	if report && !time.Now().Before(s.nextSuperCheck) {
		s.nextSuperCheck = time.Now().Add(2 * time.Second)
		if status := s.superScreen.Status(); !status.Active || status.DegradedReason != s.reportedSuperError {
			s.send(displayWireMessage{Type: "display_state", State: s.state(desktop)})
		}
	}
	if desktop != hostOrdinaryDesktop {
		return
	}
	if (s.superScreen == nil || !s.superScreen.Active()) && !s.ownsBaseline {
		if err := restoreHostDisplay(s.manager, desktop, s.log); err != nil {
			return
		}
	}
	if !s.waiting && s.pending == nil {
		return
	}
	desktop, active, authorized := s.observe(h)
	if desktop != hostOrdinaryDesktop || !active || !authorized {
		return
	}
	s.waiting = false
	if s.pending != nil {
		s.execute(*s.pending, desktop)
	} else {
		s.send(displayWireMessage{Type: "display_state", State: s.state(desktop)})
	}
}

type controllerDisplayClient struct {
	mu                         sync.Mutex
	resumeBy                   atomic.Int64
	config                     peerDisplayConfig
	saved                      peerDisplayConfig
	save                       func(peerDisplayConfig) error
	local                      func() (windisplay.Snapshot, error)
	liveLocal                  func() (windisplay.Snapshot, error)
	list, listed, acknowledged bool
	request                    displayWireMessage
	sentOn                     *webrtc.DataChannel
	active                     *webrtc.DataChannel
	state                      *displayWireState
	latest                     *displayWireResult
	log                        func(string)
	onState                    func(displayWireState)
	onResult                   func(displayWireResult)
	onUpdate                   func(*displayWireState, peerDisplayConfig, *displayWireResult)
}

type controllerMonitor struct {
	Width      uint32 `json:"controllerWidth,omitempty"`
	Height     uint32 `json:"controllerHeight,omitempty"`
	DPIPercent uint32 `json:"controllerDpiPercent,omitempty"`
	RefreshHz  uint32 `json:"controllerRefreshHz,omitempty"`
}

func (m controllerMonitor) query(fallback func() (windisplay.Snapshot, error), needSize, needDPI bool) (windisplay.Snapshot, error) {
	var s windisplay.Snapshot
	if (needSize && (m.Width == 0 || m.Height == 0)) || (needDPI && m.DPIPercent == 0) {
		if fallback == nil {
			fallback = windisplay.QueryPrimary
		}
		var err error
		if s, err = fallback(); err != nil {
			return s, err
		}
	}
	if m.Width != 0 {
		s.CurrentMode.Width = m.Width
	}
	if m.Height != 0 {
		s.CurrentMode.Height = m.Height
	}
	if m.RefreshHz != 0 {
		s.CurrentMode.RefreshHz = m.RefreshHz
	}
	if m.DPIPercent != 0 {
		s.DPI.Supported, s.DPI.CurrentPercent = true, m.DPIPercent
	}
	return s, nil
}

func superScreenRequest(enabled bool, monitor controllerMonitor, local func() (windisplay.Snapshot, error), hz uint32) displayWireMessage {
	a := &displayWireSuperScreen{Enabled: enabled}
	if enabled {
		snap, err := monitor.query(local, true, true)
		a.Width, a.Height = snap.CurrentMode.Width, snap.CurrentMode.Height
		if err != nil && monitor.Width != 0 && monitor.Height != 0 {
			a.Width, a.Height = monitor.Width, monitor.Height
		}
		if err == nil && snap.DPI.Supported {
			a.DPIPercent = snap.DPI.CurrentPercent
		}
		if hz == 0 {
			a.PreferredRefreshHz = monitor.RefreshHz
			if err == nil {
				a.PreferredRefreshHz = snap.CurrentMode.RefreshHz
			}
		}
		a.RefreshHz, a.DPIAllowNearest = hz, true
	}
	return displayWireMessage{Type: "display_super_screen_set", SuperScreen: a}
}

func (c *controllerDisplayClient) SetSuperScreen(enabled bool, monitor controllerMonitor) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.state == nil || c.active.ReadyState() != webrtc.DataChannelStateOpen {
		return errors.New("display control unavailable")
	}
	if enabled && !c.state.SuperScreenSupported {
		return errors.New("host super screen unavailable")
	}
	return c.sendLive(superScreenRequest(enabled, monitor, c.liveLocal, c.saved.RefreshHz), c.saved, false)
}

func (c *controllerDisplayClient) update() {
	if c.onUpdate != nil {
		c.onUpdate(c.state, c.saved, c.latest)
	}
}

func (c *controllerDisplayClient) detach() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active, c.state = nil, nil
	c.resumeBy.Store(0)
}

func (c *controllerDisplayClient) Apply(config peerDisplayConfig, monitor controllerMonitor, save bool) error {
	restore := true
	config.RestoreOnDisconnect = &restore
	if err := config.validate(); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == nil {
		return errors.New("display control unavailable")
	}
	if c.state.SuperScreenActive {
		save = false
	} else if config.ResolutionMode == "keep" && config.DPIMode == "keep" {
		return c.restoreLocked(save)
	}
	a, err := config.resolve(*c.state, func() (windisplay.Snapshot, error) {
		return monitor.query(c.liveLocal, config.ResolutionMode == "follow_controller", config.DPIMode == "follow_controller")
	})
	if err != nil {
		return err
	}
	return c.sendLive(displayWireMessage{Type: "display_apply", Apply: &a}, config, save)
}

func (c *controllerDisplayClient) Restore(reset bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restoreLocked(reset)
}
func (c *controllerDisplayClient) restoreLocked(reset bool) error {
	return c.sendLive(displayWireMessage{Type: "display_restore"}, defaultPeerDisplayConfig(), reset)
}

// Serialize live commands with startup auto-apply. The preference records the
// user's choice after sending the validated request, including degraded modes.
func (c *controllerDisplayClient) sendLive(msg displayWireMessage, config peerDisplayConfig, save bool) error {
	if c.active == nil || c.state == nil || c.active.ReadyState() != webrtc.DataChannelStateOpen {
		return errors.New("display control unavailable")
	}
	id, err := rendezvous.RandomHex(16)
	if err != nil {
		return err
	}
	msg.RequestID = id
	if err := sendDisplay(c.active, msg); err != nil {
		return err
	}
	c.acknowledged = true // startup intent is superseded for this session
	if save {
		config.SuperScreenOnConnect = c.saved.SuperScreenOnConnect
		if c.save == nil {
			return errors.New("display preference store unavailable")
		}
		if err := c.save(config); err != nil {
			return errors.New("could not save display preference")
		}
		c.saved = config
		c.update()
	}
	return nil
}

func effectiveDisplayDimensions(a displayWireApply, currentW, currentH uint32, options []windisplay.ResolutionOption) (uint32, uint32) {
	if a.Width == 0 {
		return currentW, currentH
	}
	if a.AllowUnsupportedResolutionFallback && !slices.ContainsFunc(options, func(r windisplay.ResolutionOption) bool { return r.Width == a.Width && r.Height == a.Height }) {
		return currentW, currentH
	}
	return a.Width, a.Height
}
func (c peerDisplayConfig) resolve(state displayWireState, local func() (windisplay.Snapshot, error)) (displayWireApply, error) {
	restore := c.restoreOnDisconnect()
	a := displayWireApply{RefreshHz: c.RefreshHz, RestoreOnDisconnect: &restore}
	var snap windisplay.Snapshot
	if c.ResolutionMode == "follow_controller" || c.DPIMode == "follow_controller" {
		if local == nil {
			local = windisplay.QueryPrimary
		}
		var err error
		snap, err = local()
		if err != nil {
			return a, err
		}
	}
	switch c.ResolutionMode {
	case "custom":
		a.Width, a.Height = c.CustomWidth, c.CustomHeight
	case "follow_controller":
		if snap.CurrentMode.Width == 0 || snap.CurrentMode.Height == 0 {
			return a, errors.New("controller resolution unavailable")
		}
		a.Width, a.Height = snap.CurrentMode.Width, snap.CurrentMode.Height
		a.AllowUnsupportedResolutionFallback = true
		a.DPIAllowNearest = true
	}
	switch c.DPIMode {
	case "recommended":
		a.DPIRecommended = true
	case "follow_controller":
		if !snap.DPI.Supported || snap.DPI.CurrentPercent == 0 {
			return a, errors.New("controller DPI unavailable")
		}
		a.DPIPercent = snap.DPI.CurrentPercent
		a.DPIAllowNearest = true
	case "custom":
		a.DPIPercent = c.CustomDPIPercent
		if state.PendingUnlock && c.ResolutionMode != "custom" {
			a.DPIByResolution = c.DPIByResolution
		} else {
			w, h := effectiveDisplayDimensions(a, state.CurrentMode.Width, state.CurrentMode.Height, state.Resolutions)
			if p, ok := c.DPIByResolution[resolutionKey(w, h)]; ok {
				a.DPIPercent = p
			}
		}
	}
	return a, nil
}
func (c *controllerDisplayClient) handle(dc *webrtc.DataChannel, msg displayWireMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch msg.Type {
	case "display_switching":
		// A deliberate capture gap may exceed the normal RTP watchdog.
		c.resumeBy.Store(time.Now().Add(captureReleaseTimeout + superScreenTimeout).UnixNano())
	case "display_resuming":
		c.resumeBy.Store(time.Now().Add(2 * time.Second).UnixNano())
	case "display_state":
		s := msg.State
		if s == nil {
			return
		}
		first := c.active != dc
		c.active, c.state = dc, s
		c.update()
		if c.onState != nil {
			c.onState(*s)
		}
		if c.list && !c.listed && !s.PendingUnlock {
			c.listed = true
			c.log(fmt.Sprintf("display: current %dx%d @ %d Hz, DPI %d%%", s.CurrentMode.Width, s.CurrentMode.Height, s.CurrentMode.RefreshHz, s.DPI.CurrentPercent))
			for _, r := range s.Resolutions {
				c.log(fmt.Sprintf("  %dx%d: %v Hz", r.Width, r.Height, r.RefreshRatesHz))
			}
			c.log(fmt.Sprintf("  DPI steps (percent): %v (recommended %d%%) %s", s.DPI.AvailablePercents, s.DPI.RecommendedPercent, s.DPI.Error))
		}
		if first && msg.StartupPending && !c.config.hasStartupIntent() && dc.ReadyState() == webrtc.DataChannelStateOpen {
			if err := sendDisplay(dc, displayWireMessage{Type: "display_ready"}); err != nil {
				c.log("display startup: " + err.Error())
			}
		}
		if c.acknowledged || c.sentOn == dc || !c.config.hasStartupIntent() {
			return
		}
		if c.config.SuperScreenOnConnect && s.SuperScreenActive {
			c.acknowledged = true
			return
		}
		if c.request.RequestID == "" {
			if c.config.SuperScreenOnConnect && s.SuperScreenSupported {
				c.request = superScreenRequest(true, controllerMonitor{}, c.local, c.config.RefreshHz)
			} else {
				if c.config.SuperScreenOnConnect {
					c.log("display: host super screen unavailable; skipping auto-enter")
					if c.config.isNoOp() {
						c.acknowledged = true
						return
					}
				}

				a, err := c.config.resolve(*s, c.local)
				if err != nil {
					c.log("display configuration: " + err.Error())
					return
				}
				c.request = displayWireMessage{Type: "display_apply", Apply: &a}
			}
			id, err := rendezvous.RandomHex(16)
			if err != nil {
				c.log("display apply: " + err.Error())
				return
			}
			c.request.RequestID = id
		}
		if err := sendDisplay(dc, c.request); err != nil {
			c.log("display apply: " + err.Error())
			return
		}
		c.sentOn = dc
	case "display_result":
		r := msg.Result
		if r == nil {
			return
		}
		if msg.RequestID == c.request.RequestID && !r.Deferred {
			c.acknowledged = true
		}
		c.latest = r
		if r.State != nil {
			c.state = r.State
		}
		c.update()
		parts := []string{"display:"}
		switch {
		case !r.OK:
			parts = append(parts, r.Error)
		case r.Deferred:
			parts = append(parts, "deferred until unlock")
		case r.State != nil:
			s := r.State
			parts = append(parts, fmt.Sprintf("%dx%d @ %d Hz, DPI %d%%", s.CurrentMode.Width, s.CurrentMode.Height, s.CurrentMode.RefreshHz, s.DPI.CurrentPercent))
		}
		if r.DegradedReason != "" {
			parts = append(parts, r.DegradedReason)
		}
		c.log(strings.Join(parts, " "))
		if c.onResult != nil {
			c.onResult(*r)
		}
	}
}
