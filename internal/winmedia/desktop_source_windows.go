//go:build windows && cgo

package winmedia

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/wininput"
)

type desktopCapture interface {
	beginCapture(bool) (input.CursorOwner, error)
	frameSize() (int, int)
	geometry() (input.Rect, bool)
	grab([]byte, int, int) (bool, error)
	includeCursor() error
	backendName() string
	close()
}

type desktopBackend struct {
	bindThread     func() (func(), error)
	open           func(bindDesktop bool, kind hostaccess.Desktop, preferDXGI bool) (desktopCapture, error)
	openWGC        func(bindDesktop bool) (desktopCapture, error)
	observeDesktop func() (hostaccess.Desktop, string)
	allowLogin     func() bool
}

func nativeDesktopBackend() desktopBackend {
	backend := desktopBackend{
		open: func(bind bool, kind hostaccess.Desktop, preferDXGI bool) (desktopCapture, error) {
			if kind != hostaccess.UserDesktop && kind != hostaccess.LoginScreen {
				return nil, ErrCaptureLost
			}
			c, err := capturePrimary(bind, kind == hostaccess.LoginScreen, preferDXGI)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
		observeDesktop: wininput.DesktopObservation,
		bindThread:     bindCaptureThread,
	}
	if canAutoUpgradeWGC() {
		backend.openWGC = func(bind bool) (desktopCapture, error) {
			c, err := capturePrimaryWithBackend(bind, false, false, captureBackendWGC)
			if err != nil {
				return nil, err
			}
			return c, nil
		}
	}
	return backend
}

// The source owns its capture on the media thread and retains the last encoder
// dimensions during a pause so that neutral frames keep the stream alive.
type desktopSource struct {
	generation uint64         // advances even if a reopened capture reuses its device
	lastGPUTex unsafe.Pointer // borrowed from the active capture until the next grab or close
	stats      captureStats
	damage     CaptureDamageStats
	path       CapturePath
	desktopBackend
	// A picker selection retains the explicitly chosen WGC item through a
	// pause. Choosing another item or accepting a changed size needs consent.
	fixedSelection               bool
	selectionSized               bool
	selectionClosed              func() bool
	verifySelection              func([]byte) (bool, error)
	ctl                          SourceControl
	window                       *window
	log                          LogFunc
	cap                          desktopCapture
	capturedDesktop              hostaccess.Desktop
	lastDesktop                  hostaccess.Desktop
	loginOpenFailures            int
	firstFrameLogged             bool
	lastPauseReason              string
	lastPauseLog                 time.Time
	lastDIBLog, lastCPULog       time.Time
	width, height                int
	rect                         input.Rect
	owner                        input.CursorOwner
	revoked, paused, ready       bool
	awaitFresh                   bool
	awaitFreshSince              time.Time
	wgcCursorFailed              bool
	wgcProbeActive               bool
	wgcUpgraded                  bool
	stall                        captureStallGuard
	opened, retry, checkGeometry time.Time
	pacer                        capturePacer
	refineDue                    time.Time
	refinePending                bool
	keyInput                     bool
	lastPlaceholder              time.Time
	forceIDR, waitIDR            bool
	tags                         frameReceipts
}

type surfaceCapture interface {
	d3dDevice() unsafe.Pointer
	grabSurface([]byte, int, int, int, bool) (bool, unsafe.Pointer, error)
}

func (d *desktopSource) d3dDevice() unsafe.Pointer {
	if d != nil {
		if c, ok := d.cap.(surfaceCapture); ok {
			return c.d3dDevice()
		}
	}
	return nil
}
func (d *desktopSource) close() {
	d.lastGPUTex = nil
	d.cancelRefinement()
	d.clearFreshWait()
	d.wgcProbeActive, d.wgcUpgraded = false, false
	if d.cap != nil {
		d.cap.close()
		d.cap = nil
		d.path = CaptureUnknown
		d.capturedDesktop = hostaccess.Unknown
	}
}

// Return the eligible target and a pause reason from the same observation.
// Keep this check allocation-free when capture can continue.
func (d *desktopSource) eligibleDesktop() (hostaccess.Desktop, string) {
	kind, diag := d.observeDesktop()
	switch kind {
	case hostaccess.UserDesktop:
	case hostaccess.LoginScreen:
		switch {
		case d.ctl.hdr10():
			return hostaccess.Unknown, "login desktop ineligible for HDR capture"
		case d.fixedSelection:
			return hostaccess.Unknown, "login desktop ineligible: fixed-selection"
		case d.revoked:
			return hostaccess.Unknown, "login desktop ineligible: revoked"
		case d.ctl.Mode == ViewerReadOnly:
			return hostaccess.Unknown, "login desktop ineligible: read-only"
		case d.allowLogin == nil || !d.allowLogin():
			return hostaccess.Unknown, "login desktop ineligible: policy-denied"
		}
	default:
		if d.cap != nil {
			return hostaccess.Unknown, "desktop changed (" + desktopLabel(d.capturedDesktop) + " -> unknown: " + diag + ")"
		}
		return hostaccess.Unknown, "desktop unavailable (" + diag + ")"
	}
	if d.cap != nil && d.capturedDesktop != kind {
		return kind, "desktop changed (" + desktopLabel(d.capturedDesktop) + " -> " + desktopLabel(kind) + ")"
	}
	return kind, ""
}

func (d *desktopSource) verifyDesktop(now time.Time) bool {
	_, reason := d.eligibleDesktop()
	if reason != "" {
		d.lostReason(now, reason)
		return false
	}
	return true
}

const staticRefineDelay = 140 * time.Millisecond

func (d *desktopSource) cancelRefinement() {
	d.refinePending, d.refineDue = false, time.Time{}
}

func (d *desktopSource) refinementDue(now time.Time) bool {
	return d.refinePending && !now.Before(d.refineDue)
}

func (d *desktopSource) transition() {
	d.lastGPUTex = nil
	d.cancelRefinement()
	d.clearFreshWait()
	d.forceIDR, d.waitIDR = true, true
	d.tags = frameReceipts{}
	d.pacer = capturePacer{}
}

func (d *desktopSource) pause() {
	d.clearFreshWait()
	d.wgcProbeActive = false
	if !d.paused {
		d.ready, d.paused = false, true
		d.lastPlaceholder = time.Time{}
		d.transition()
		if d.ctl.Suspended != nil {
			d.ctl.Suspended()
		}
	}
}

func (d *desktopSource) lost(now time.Time) {
	d.close()
	d.pause()
	d.retry = now.Add(350 * time.Millisecond)
}

func (d *desktopSource) lostReason(now time.Time, reason string) {
	if d.log != nil && (!d.paused || reason != d.lastPauseReason || now.Sub(d.lastPauseLog) >= 3*time.Second) {
		d.log("capture paused (" + reason + "); retrying")
		d.lastPauseReason, d.lastPauseLog = reason, now
	}
	d.lost(now)
}

const loginDXGIOpenAttempts = 4

func (d *desktopSource) openDesktop(kind hostaccess.Desktop) (desktopCapture, error) {
	preferDXGI := kind == hostaccess.LoginScreen && d.loginOpenFailures < loginDXGIOpenAttempts
	c, err := d.open(d.window == nil, kind, preferDXGI)
	var dxgiErr *preferredDXGIOpenError
	if preferDXGI && errors.As(err, &dxgiErr) {
		if dxgiErr.unsupported {
			d.loginOpenFailures = loginDXGIOpenAttempts
			return d.open(d.window == nil, kind, false)
		}
		d.loginOpenFailures++
	}
	return c, err
}

func desktopLabel(kind hostaccess.Desktop) string {
	switch kind {
	case hostaccess.UserDesktop:
		return "user-desktop"
	case hostaccess.LoginScreen:
		return "login-screen"
	default:
		return "unknown"
	}
}

func captureDesktopLabel(kind hostaccess.Desktop) string {
	return "capture [" + desktopLabel(kind) + "]"
}

func (d *desktopSource) captureError(now time.Time, err error) error {
	if errors.Is(err, ErrCaptureLost) {
		d.lostReason(now, err.Error())
		return nil
	}
	return err
}

func (d *desktopSource) checkControls(now time.Time) error {
	if !pumpMessages(d.window) {
		return ErrWindowClosed
	}
	if err := checkHostControls(d.window, d.ctl); err != nil {
		return err
	}
	if d.ctl.Mode == ViewerReadOnly || d.revoked {
		return nil
	}
	if d.window != nil && d.window.takeRevokeClick() && d.ctl.Revoke != nil {
		if err := d.ctl.Revoke(); err != nil {
			return err
		}
	}
	if d.ctl.Revoked == nil || !d.ctl.Revoked() {
		return nil
	}
	d.revoked = true
	d.wgcProbeActive = false
	d.transition()
	if d.cap != nil {
		// Wait for cursor-inclusive pixels. An async source can keep its old
		// cursor-free surface cached until the next paint.
		d.ready = false
		d.opened = now
	}
	checkingSelection := d.verifySelection != nil
	d.verifySelection = nil
	if d.window != nil {
		if checkingSelection {
			d.window.markSharing(ViewerReadOnly)
		}
		d.window.markRevoked()
	}
	if d.cap != nil {
		return d.captureError(now, d.cap.includeCursor())
	}
	return nil
}

// prepare can replace the native capture. The encoder adopts its dimensions
// before the first grab. The owning thread pumps messages between retries.
func (d *desktopSource) prepare(now time.Time) error {
	if err := d.checkControls(now); err != nil {
		return err
	}
	if d.selectionClosed != nil && d.selectionClosed() {
		return ErrSelectionRequired
	}
	kind, reason := d.eligibleDesktop()
	if kind != d.lastDesktop {
		d.lastDesktop, d.loginOpenFailures = kind, 0
	}
	if d.cap == nil && now.Before(d.retry) {
		return nil
	}
	if reason != "" {
		d.lostReason(now, reason)
		return nil
	}
	// The host's input/status check can observe a whole transition between
	// capture ticks. Discard even a still-working native capture in that case.
	if d.ready && !d.revoked && d.ctl.NeedsSelection != nil && d.ctl.NeedsSelection() {
		d.lostReason(now, "selection invalidated")
		return nil
	}
	if d.cap == nil {
		c, err := d.openDesktop(kind)
		if err != nil {
			return d.captureError(now, fmt.Errorf("%s: %w", captureDesktopLabel(kind), err))
		}
		d.generation++
		d.cap, d.capturedDesktop = c, kind
		if !d.verifyDesktop(now) {
			return nil
		}
		exclude := d.ctl.Mode != ViewerReadOnly && !d.revoked
		if err = d.beginCapture(c, exclude); err != nil {
			return d.captureError(now, err)
		}
		w, h := c.frameSize()
		if d.fixedSelection && d.selectionSized && (w != d.width || h != d.height) {
			return ErrSelectionRequired
		}
		if CaptureFPS(w, h) == 0 {
			return fmt.Errorf("invalid capture dimensions: %dx%d", w, h)
		}
		d.width, d.height = w, h
		d.selectionSized = true
		d.opened, d.checkGeometry = now, now
		d.firstFrameLogged = false
		if d.log != nil {
			d.log(fmt.Sprintf("%s: %s (%dx%d)", captureDesktopLabel(kind), c.backendName(), w, h))
			if kind == hostaccess.UserDesktop && d.ctl.Mode != ViewerReadOnly && !d.revoked && d.owner == input.CursorInVideo {
				d.log("cursor exclusion unavailable; using in-video cursor")
			}
		}
	}
	// A read-only picker may share any window. Verify primary geometry only
	// for direct capture or a previously challenged control selection.
	if !now.Before(d.checkGeometry) {
		return d.checkPrimary(now)
	}
	return nil
}

func (d *desktopSource) startCapture(c desktopCapture, exclude bool, generation uint64) (input.CursorOwner, error) {
	if native, ok := c.(interface {
		beginCaptureForFormat(bool, SourceControl, uint64) (input.CursorOwner, error)
	}); ok {
		return native.beginCaptureForFormat(exclude, d.ctl, generation)
	}
	if d.ctl.hdr10() {
		return 0, errors.New("capture backend has no P010 support")
	}
	return c.beginCapture(exclude)
}

func (d *desktopSource) beginCapture(c desktopCapture, exclude bool) (err error) {
	d.owner, err = d.startCapture(c, exclude, d.generation)
	return err
}

func (d *desktopSource) checkPrimary(now time.Time) error {
	d.checkGeometry = now.Add(250 * time.Millisecond)
	if d.fixedSelection && (d.ctl.Mode == ViewerReadOnly || d.revoked) {
		return nil
	}
	rect, ok := d.cap.geometry()
	if !ok || rect.Width <= 0 || rect.Height <= 0 || (d.ready && d.rect != rect) {
		if !d.verifyDesktop(now) {
			return nil
		}
		if d.fixedSelection {
			return errPrimary()
		}
		reason := "primary display changed"
		if capture, ok := d.cap.(interface{ lastLoss() string }); ok {
			if detail := capture.lastLoss(); detail != "" {
				reason = detail
			}
		}
		if d.wgcProbeActive {
			d.failWGCProbe(now, reason)
		} else {
			d.lostReason(now, reason)
		}
		return nil
	}
	d.rect = rect
	if d.ready && d.capturedDesktop == hostaccess.UserDesktop && d.ctl.ObserveSource != nil {
		d.ctl.ObserveSource()
	}
	return nil
}

// Only a verified native frame accounts for input. Encoder submissions
// (including keepalives) and subsequent motion cannot extend the deadline.
type captureStallGuard struct {
	lastFresh, firstActivity time.Time
	dxgiRetryAfter           time.Time
	wgcTimeout, dxgiTimeout  time.Duration
}

func (d *desktopSource) stalledAfterInput(now time.Time) bool {
	g := &d.stall
	if d.fixedSelection || d.revoked || d.ctl.Mode == ViewerReadOnly || d.ctl.InputActivity == nil ||
		d.capturedDesktop != hostaccess.UserDesktop || g.lastFresh.IsZero() {
		return false
	}
	if g.firstActivity.IsZero() {
		at := d.ctl.InputActivity()
		if !at.After(g.lastFresh) || (!d.wgcUpgraded && at.Before(g.dxgiRetryAfter)) {
			return false
		}
		g.firstActivity = at
	}
	elapsed := now.Sub(g.firstActivity)
	switch {
	case d.wgcUpgraded:
		if elapsed < g.wgcTimeout {
			return false
		}
		d.wgcCursorFailed = true
		d.lostReason(now, "WGC stale after input, falling back to DXGI")
	case d.path == CaptureDXGIVP || d.path == CaptureDXGICPU || d.path == CaptureGDIDIB:
		if elapsed < g.dxgiTimeout {
			return false
		}
		// Require a new input after the cooldown, even if the reopened
		// desktop remains unchanged after a click on the wallpaper.
		g.dxgiRetryAfter = now.Add(30 * time.Second)
		d.lostReason(now, "stale capture after input")
	default:
		return false
	}
	return true
}

const freshWaitTimeout = 2 * time.Second

func (d *desktopSource) holdForFresh(now time.Time) {
	d.lastGPUTex = nil
	d.pacer = capturePacer{}
	d.cancelRefinement()
	d.awaitFresh, d.awaitFreshSince = true, now
}

func (d *desktopSource) clearFreshWait() {
	d.awaitFresh, d.awaitFreshSince = false, time.Time{}
}

func (d *desktopSource) tryUpgradeCursorToWGC(now time.Time) bool {
	wgcCap, err := d.openWGC(d.window == nil)
	if err == nil {
		owner, startErr := d.startCapture(wgcCap, true, d.generation+1)
		switch {
		case startErr != nil:
			err = startErr
		case owner != input.CursorSeparate:
			err = errors.New("cursor exclusion unavailable")
		default:
			w, h := wgcCap.frameSize()
			if w != d.width || h != d.height {
				err = fmt.Errorf("capture size changed from %dx%d to %dx%d", d.width, d.height, w, h)
			} else if d.ready {
				if rect, ok := wgcCap.geometry(); !ok || rect != d.rect {
					err = errors.New("primary display geometry changed or could not be verified")
				}
			}
		}
		if err != nil {
			wgcCap.close()
		}
	}
	if err != nil {
		d.wgcCursorFailed = true
		if d.log != nil {
			d.log(fmt.Sprintf("capture cursor: WGC cursor-exclusion probe failed (%v); staying on DXGI in-video cursor", err))
		}
		return false
	}

	d.cap.close()
	d.cap = wgcCap
	d.generation++
	d.owner = input.CursorSeparate
	d.path = CaptureUnknown
	d.holdForFresh(now)
	d.wgcProbeActive, d.wgcUpgraded = true, true
	d.firstFrameLogged = false
	if d.log != nil {
		d.log("capture cursor: separate DXGI pointer plane unavailable, switched to WGC (IsCursorCaptureEnabled=false) for separate local cursor")
	}
	return true
}

func (d *desktopSource) failWGCProbe(now time.Time, reason string) {
	d.wgcCursorFailed = true
	d.wgcProbeActive = false
	if d.log != nil {
		d.log("capture cursor: WGC produced no frame; falling back to DXGI in-video cursor")
	}
	d.lostReason(now, reason)
}

func (d *desktopSource) placeholder(now time.Time, raw []byte, key bool) bool {
	d.lastGPUTex = nil
	d.pause()
	// There is no CPU or login-desktop fallback for a PQ stream. During
	// reacquisition, withhold output until a fresh P010 surface is ready.
	if d.ctl.hdr10() {
		return false
	}
	if !key && !d.lastPlaceholder.IsZero() && now.Sub(d.lastPlaceholder) < time.Second {
		return false
	}
	if d.ctl.Chroma444 {
		clear(raw)
		return true
	}
	luma := d.width * d.height
	for i := range raw[:luma] {
		raw[i] = 24
	}
	for i := range raw[luma:] {
		raw[luma+i] = 128
	}
	return true
}

func (d *desktopSource) next(now time.Time, raw []byte, key bool) (bool, error) {
	return d.nextFrame(now, 0, raw, key, false)
}
func (d *desktopSource) nextSurface(now time.Time, timeout int, raw []byte, key bool) (bool, error) {
	return d.nextFrame(now, timeout, raw, key, true)
}
func (d *desktopSource) nextFrame(now time.Time, timeout int, raw []byte, key, wantGPU bool) (bool, error) {
	if d.cap == nil {
		return d.placeholder(now, raw, key), nil
	}
	var fresh bool
	var tex unsafe.Pointer
	var err error
	if d.ctl.hdr10() {
		c, ok := d.cap.(interface {
			grabColorSurface(int, uint64) (bool, unsafe.Pointer, error)
		})
		if !ok || !wantGPU {
			return false, errors.New("HDR10 requires a same-device GPU encoder")
		}
		fresh, tex, err = c.grabColorSurface(timeout, d.generation)
	} else if c, ok := d.cap.(surfaceCapture); ok {
		pixels := raw
		if d.verifySelection != nil {
			// The nonce verifier consumes only NV12. These pixels are never encoded.
			pixels = raw[:FrameBytes(d.width, d.height)]
		}
		fresh, tex, err = c.grabSurface(pixels, d.width, d.height, timeout, wantGPU && d.verifySelection == nil)
	} else {
		fresh, err = d.cap.grab(raw, d.width, d.height)
	}
	var ownerChanged, cursorChanged, recovered bool
	if provider, ok := d.cap.(interface{ takeStats() captureStats }); ok {
		s := provider.takeStats()
		cursorChanged = s.cursorInVideo && s.mouseUpdated
		ownerChanged = fresh && !d.revoked && d.owner == input.CursorSeparate && s.cursorInVideo
		for i, n := range s.frames {
			d.stats.frames[i] += n
		}
		d.stats.grabs += s.grabs
		d.stats.skips += s.skips
		d.stats.grabNs += s.grabNs
		d.stats.dxgiTimeout += s.dxgiTimeout
		d.stats.dxgiAccum += s.dxgiAccum
		if fresh && s.path != d.path {
			d.path = s.path
			if d.log != nil && d.path == CaptureGDIDIB && now.Sub(d.lastDIBLog) >= 5*time.Second {
				d.lastDIBLog = now
				d.log(fmt.Sprintf("capture fallback: gdi-dib reason=%s pointerVisible=%t lastMouseUpdate=%t cursorInfoOK=%t cursorFlags=%#x",
					s.dibReason, s.pointerVisible, s.mouseUpdated, s.cursorInfoOK, s.cursorFlags))
			}
			if d.log != nil && d.path == CaptureDXGICPU && now.Sub(d.lastCPULog) >= 5*time.Second {
				d.lastCPULog = now
				d.log("capture fallback: " + d.path.String())
			}
		}
	}
	if err != nil {
		if d.wgcProbeActive {
			d.failWGCProbe(now, err.Error())
			return d.placeholder(now, raw, key), nil
		}
		if err = d.captureError(now, err); err != nil {
			return false, err
		}
		return d.placeholder(now, raw, key), nil
	}
	if rec, ok := d.cap.(interface{ takeRecoveries() int }); ok {
		if n := rec.takeRecoveries(); n > 0 {
			recovered = true
			d.cancelRefinement()
			if d.log != nil {
				d.log(fmt.Sprintf("capture recovered in-place (dxgi access lost x%d)", n))
			}
			if !fresh && d.ready && !d.awaitFresh {
				// ReleaseFrame can fail after overwriting either the CPU buffer
				// or borrowed texture. Repeated recoveries keep the first deadline.
				d.holdForFresh(now)
			}
		}
	}
	// Bracket native delivery even in read-only mode. A desktop change during
	// a grab must not submit those pixels or leave the old desktop onscreen.
	if !d.verifyDesktop(now) {
		return d.placeholder(now, raw, key), nil
	}
	// Publish a new policy before tagging the first cursor-inclusive frame.
	// Reuse selection's geometry checks, receipt reset and IDR boundary.
	probeReady := fresh && d.wgcProbeActive
	if (!d.ready || ownerChanged || probeReady) && (!d.awaitFresh || fresh) {
		if d.verifySelection != nil {
			if now.Sub(d.opened) >= 12*time.Second {
				return false, errPrimary()
			}
			if fresh {
				seen, err := d.verifySelection(raw)
				if err != nil {
					return false, err
				}
				if seen {
					d.verifySelection = nil
				}
			}
			// No unchallenged pixels may be encoded. Wait for a delivery
			// after removal of the visible nonce before issuing a receipt.
			return d.placeholder(now, raw, key), nil
		}
		if !fresh {
			timeout := 2 * time.Second
			if d.capturedDesktop == hostaccess.LoginScreen {
				// Let native DXGI finish its three-second startup grace period.
				timeout = 4 * time.Second
			}
			if now.Sub(d.opened) >= timeout {
				d.lostReason(now, "initial frame timeout")
			}
			return d.placeholder(now, raw, key), nil
		}
		if ownerChanged {
			if !d.ctl.hdr10() && !d.fixedSelection && d.capturedDesktop == hostaccess.UserDesktop &&
				d.ctl.Mode != ViewerReadOnly && d.openWGC != nil && !d.wgcCursorFailed &&
				!d.wgcProbeActive && d.tryUpgradeCursorToWGC(now) {
				return false, nil
			}
			d.owner = input.CursorInVideo
			if d.log != nil {
				d.log("capture cursor: separate DXGI pointer plane unavailable, switching to in-video cursor")
			}
		}
		publishSelection := d.ctl.Mode != ViewerReadOnly && !d.revoked && (d.ctl.SelectedGeometry != nil || d.ctl.SelectedDesktop != nil || d.ctl.Selected != nil)
		if publishSelection || probeReady {
			if err := d.checkPrimary(now); err != nil {
				return false, err
			}
			if d.cap == nil {
				return d.placeholder(now, raw, key), nil
			}
		}
		if publishSelection {
			var err error
			if d.ctl.SelectedGeometry != nil {
				src, ok := d.cap.(interface{ physicalPrimary() (input.Rect, bool) })
				if !ok || d.capturedDesktop != hostaccess.UserDesktop {
					return false, ErrOrdinaryDesktopUnavailable
				}
				physical, ok := src.physicalPrimary()
				if !ok {
					return false, ErrOrdinaryDesktopUnavailable
				}
				err = d.ctl.SelectedGeometry(d.capturedDesktop, d.rect, d.owner, physical, d.width, d.height)
			} else if d.ctl.SelectedDesktop != nil {
				err = d.ctl.SelectedDesktop(d.capturedDesktop, d.rect, d.owner)
			} else if d.capturedDesktop != hostaccess.UserDesktop {
				err = ErrOrdinaryDesktopUnavailable
			} else {
				err = d.ctl.Selected(d.rect, d.owner)
			}
			if err != nil {
				if errors.Is(err, ErrOrdinaryDesktopUnavailable) || errors.Is(err, ErrCaptureLost) {
					d.lostReason(now, err.Error())
					return d.placeholder(now, raw, key), nil
				}
				if d.ctl.Revoked == nil || !d.ctl.Revoked() {
					return false, err
				}
			}
		}
		if probeReady {
			d.wgcProbeActive = false
		}
		d.loginOpenFailures = 0
		if !d.firstFrameLogged {
			d.firstFrameLogged = true
			if d.log != nil {
				d.log(captureDesktopLabel(d.capturedDesktop) + ": first frame ready")
			}
		}
		d.ready, d.paused = true, false
		d.transition()
	}
	if d.awaitFresh && !fresh {
		if now.Sub(d.awaitFreshSince) >= freshWaitTimeout {
			if d.wgcProbeActive {
				d.failWGCProbe(now, "wgc first frame timeout")
			} else {
				d.lostReason(now, "dxgi recovery timeout")
			}
			return d.placeholder(now, raw, key), nil
		}
		return false, nil
	}
	if !fresh && d.stalledAfterInput(now) {
		return d.placeholder(now, raw, key), nil
	}
	if fresh {
		d.stall.lastFresh, d.stall.firstActivity = now, time.Time{}
		baseline := d.lastGPUTex != nil && !d.awaitFresh && !recovered && !d.pacer.last.IsZero()
		d.clearFreshWait()
		d.lastGPUTex = tex
		var damage FrameDamageInfo
		if provider, ok := d.cap.(interface{ latestDamage() FrameDamageInfo }); ok {
			damage = provider.latestDamage()
			d.damage.record(damage)
			if notify := d.ctl.OnCaptureDamage; notify != nil {
				notify(d.damage)
			}
		}
		if tex != nil {
			d.pacer.pending.clear()
			// Deltas refer to the preceding acquisition. A busy encoder may
			// still owe us that change even when this delivery is static.
			static := baseline && d.path == CaptureDXGIVP && !cursorChanged && damage.Static()
			d.pacer.changed = d.pacer.changed || !static
		}
	}
	due := d.pacer.due(now, raw, fresh && tex == nil, key || (d.lastGPUTex != nil && d.forceIDR))
	d.keyInput = key
	// An emitted IDR restores two quick repeats in the pipeline. Do not
	// add a delayed third one, even for an unsolicited keyframe.
	if d.pacer.changed || key || d.forceIDR || d.pacer.trailing > 1 || d.capturedDesktop != hostaccess.UserDesktop {
		d.cancelRefinement()
	}
	if fresh {
		if d.pacer.changed {
			d.stats.changed++
		} else {
			d.stats.equal++
		}
	}
	return due || d.refinementDue(now), nil
}

func (d *desktopSource) recordSubmission(at time.Time, pixels []byte, key, accepted bool) {
	if d.awaitFresh {
		return
	}
	// A drain wake or transition can add a key request after nextFrame.
	d.keyInput = key
	if key {
		d.cancelRefinement()
	}
	p := &d.pacer
	if p.changed {
		d.stats.changedInputs.record(accepted)
		if !accepted && d.lastGPUTex == nil {
			if len(p.pending.pixels) == 0 {
				p.pending.retain(pixels, at, key)
			} else {
				p.pending.key = p.pending.key || key
			}
		}
	} else if p.trailing > 0 || d.refinementDue(at) {
		d.stats.repeatInputs.record(accepted)
	}
}

func (d *desktopSource) pendingOnDrain(now time.Time, w, h int, hasCredit func() bool) (*pendingCapture, error) {
	if d.awaitFresh || len(d.pacer.pending.pixels) == 0 || !hasCredit() {
		return nil, nil
	}
	if err := d.prepare(now); err != nil {
		return nil, err
	}
	if !d.ready || d.width != w || d.height != h {
		d.pacer.pending.clear()
	}
	if len(d.pacer.pending.pixels) == 0 {
		return nil, nil
	}
	return &d.pacer.pending, nil
}

// Match every accepted sample, including neutral frames, to its MFT output.
// Clearing this table on transitions discards queued old pixels and grants.
func (d *desktopSource) accepted(now time.Time, ts int64, raw []byte) {
	var tag FrameTag
	if d.ready && !d.verifyDesktop(now) {
		return
	}
	if d.ready {
		if d.lastGPUTex != nil {
			raw = nil
		}
		changed := d.pacer.changed
		d.pacer.accepted(now, raw)
		if changed && d.capturedDesktop == hostaccess.UserDesktop && !d.keyInput && !d.forceIDR {
			// Keep the first quick repeat. Start the quiet interval only once
			// the encoder accepts the motion, including a retry on drain.
			d.pacer.trailing = 1
			d.refinePending, d.refineDue = true, now.Add(staticRefineDelay)
		} else if d.refinementDue(now) {
			d.cancelRefinement()
		}
		if !d.revoked && d.ctl.Issue != nil {
			if f, ok := d.ctl.Issue(); ok {
				tag = f
			}
		}
	} else {
		d.lastPlaceholder = now
	}
	d.tags.put(ts, tag)
}

func (d *desktopSource) output(ts int64, au []byte) (FrameTag, bool) {
	return d.outputPicture(ts, !d.waitIDR || sourceKeyFrame(d.ctl.VideoCodec, au))
}

func (d *desktopSource) outputPicture(ts int64, key bool) (FrameTag, bool) {
	tag, ok := d.tags.take(ts)
	if !ok {
		return FrameTag{}, false
	}
	// An async MFT may drain between capture ticks. Recheck before emitting
	// ordinary pixels, including cached keepalives from an idle desktop.
	if d.ready && !d.verifyDesktop(time.Now()) {
		return FrameTag{}, false
	}
	if d.waitIDR {
		if !key {
			return FrameTag{}, false
		}
		d.waitIDR = false
	}
	return tag, true
}
