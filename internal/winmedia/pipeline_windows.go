//go:build windows && cgo

package winmedia

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/media"
	"runtime/cgo"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

// Source always runs in the initiating user's process. It never creates a
// capture session in pattern mode. The source thread owns and closes its capture.
func Source(ctx context.Context, mode string, force *atomic.Bool, emit func(Sample) error, log LogFunc) error {
	return SourceWithControl(ctx, mode, force, emit, log, SourceControl{})
}
func SourceWithControl(ctx context.Context, mode string, force *atomic.Bool, emit func(Sample) error, log LogFunc, ctl SourceControl) error {
	return runSource(ctx, mode, force, emit, log, ctl, Pattern)
}

func runSource(ctx context.Context, mode string, force *atomic.Bool, emit func(Sample) error, log LogFunc, ctl SourceControl, pattern func([]byte, uint32)) error {
	return runSourceWithBackend(ctx, mode, force, emit, log, ctl, pattern, nativeDesktopBackend())
}

func runSourceWithBackend(ctx context.Context, mode string, force *atomic.Bool, emit func(Sample) error, log LogFunc, ctl SourceControl, pattern func([]byte, uint32), backend desktopBackend) error {
	if mode != "desktop" && mode != "picker" && mode != "pattern" {
		return fmt.Errorf("unknown source %q", mode)
	}
	if err := ctl.resolveVideoFormat(mode); err != nil {
		return err
	}
	format := streamFormat{codec: ctl.VideoCodec, bgra: ctl.Chroma444}
	if format.codec == "" {
		format.codec = "h264"
	}
	if format.codec != "hevc" && (format.bgra || (format.codec != "h264" && format.codec != "av1")) {
		return fmt.Errorf("unsupported source codec %q (444=%t)", format.codec, format.bgra)
	}
	chroma := "4:2:0"
	if format.bgra {
		chroma = "4:4:4"
	}
	needWindow, err := sourceNeedsWindow(mode, ctl)
	if err != nil {
		return err
	}
	if mode == "desktop" && !needWindow && backend.bindThread != nil {
		release, err := backend.bindThread()
		if err != nil {
			return err
		}
		defer release() // after stop() releases the WinRT STA
	}
	if err := start(); err != nil {
		return err
	}
	defer stop()
	// Keep short native waits responsive for the lifetime of the host source.
	if err := windows.TimeBeginPeriod(1); err == nil {
		defer windows.TimeEndPeriod(1)
	}
	var w *window
	var desktop *desktopSource
	var e error
	encW, encH := Width, Height
	if needWindow {
		if mode == "desktop" {
			w, e = openDirectShareWindow(ctl.Mode)
		} else {
			w, e = openWindow(sharingWindow)
		}
		if e != nil {
			return e
		}
		defer w.close()
	}
	if mode == "desktop" {
		if backend.allowLogin == nil && ctl.AllowLoginDesktop != nil {
			backend.allowLogin = ctl.AllowLoginDesktop
		}
		desktop = &desktopSource{
			desktopBackend: backend, ctl: ctl, window: w, log: log, width: Width, height: Height,
			stall: captureStallGuard{wgcTimeout: 2 * time.Second, dxgiTimeout: 3 * time.Second},
		}
		defer desktop.close()
	} else if mode == "picker" {
		cap, err := chooseTarget(ctx, w, log)
		if err != nil {
			return err
		}
		defer cap.close()
		selected := retainedSelection{cap}
		desktop = &desktopSource{
			desktopBackend: desktopBackend{
				open: func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return selected, nil }, observeDesktop: backend.observeDesktop,
			},
			fixedSelection: true, selectionClosed: cap.selectionClosed, width: Width, height: Height, ctl: ctl, window: w, log: log,
		}
		w.markSharing(ctl.Mode)
		if ctl.Mode != ViewerReadOnly {
			var nonce [8]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return err
			}
			w.showMark(binary.BigEndian.Uint64(nonce[:]))
			log("Verifying primary display: keep the host sharing window visible.")
			desktop.verifySelection = func(raw []byte) (bool, error) {
				seen, err := w.seesMark(cap, raw)
				if seen {
					w.markSharing(ctl.Mode)
				}
				return seen, err
			}
		}
	}
	if desktop != nil {
		if err := desktop.prepare(time.Now()); err != nil {
			return err
		}
		encW, encH = desktop.width, desktop.height
	}
	inputBuffer := func(w, h int) []byte {
		if ctl.hdr10() {
			return nil
		}
		return make([]byte, format.inputBytes(w, h))
	}
	raw := inputBuffer(encW, encH)
	type settings struct {
		uncappedAuto bool
		fps          int
		bitrate      uint32
		allowHW      bool
	}
	level := encoderLevel(ctl.MaxH264Level)
	if format.codec != "h264" {
		level = 0
	}
	requested := func(w, h int) settings {
		var mode uint32
		if ctl.EncoderMode != nil {
			mode = ctl.EncoderMode.Load()
		}
		fps := ctl.requestedFPS(ctl.maxSourceFPS(format.maxFPS(w, h, level)))
		rate, uncappedAuto := ctl.requestedBitrate(TargetBitrate(w, h, fps))
		if ctl.hdr10() {
			rate = min(rate, hdrMaxTarget)
		}
		return settings{fps: fps, bitrate: rate, allowHW: mode != EncoderModeSoftware, uncappedAuto: uncappedAuto}
	}
	if format.maxFPS(encW, encH, level) == 0 {
		return fmt.Errorf("invalid capture dimensions: %dx%d", encW, encH)
	}
	var skipNVENC, softwareOnly bool // remember runtime failures until the user changes encoder mode
	boundDevice := desktop.d3dDevice()
	var generation uint64
	if desktop != nil {
		generation = desktop.generation
	}
	open := func(w, h int, s *settings) (*transform, error) {
		if ctl.hdr10() {
			if !s.allowHW {
				return nil, errors.New("HDR10 requires a hardware encoder")
			}
			return openHDREncoder(ctl, w, h, s.fps, s.bitrate, desktop.d3dDevice(), desktop.generation)
		}
		rate := s.bitrate
		if s.uncappedAuto {
			// Only uncapped Auto can let the MFT fallback recompute at a lower FPS.
			rate = 0
		}
		var enc *transform
		var err error
		if skipNVENC {
			enc, err = format.openMFT(w, h, s.fps, rate, s.allowHW && !softwareOnly, level)
		} else {
			enc, err = format.openEncoderWithDevice(w, h, s.fps, rate, s.allowHW, level, desktop.d3dDevice())
		}
		if err == nil {
			s.fps, s.bitrate = enc.FPS, enc.targetBitrate
		}
		return enc, err
	}
	active := requested(encW, encH)
	prefs := preferenceDebounce[settings]{observed: active}
	enc, e := open(encW, encH, &active)
	if e != nil {
		return e
	}
	defer func() { enc.close() }()
	var lastStatus ActiveMediaStatus
	publishStatus := func() {
		if ctl.OnMediaStatus == nil {
			return
		}
		var path CapturePath
		if desktop != nil {
			path = desktop.path
		}
		s := ActiveMediaStatus{
			Width: encW, Height: encH, EffectiveFPS: active.fps,
			MaxFPSForRes: ctl.maxSourceFPS(format.maxFPS(encW, encH, enc.Level)),
			BitrateBps:   min(active.bitrate, enc.bitrateLimit), H264Level: enc.Level,
			CapturePath: path, EncoderName: enc.Name, Codec: format.codec, Chroma: chroma,
		}
		if s != lastStatus {
			lastStatus = s
			ctl.OnMediaStatus(s)
		}
	}
	logEncoder := func() {
		publishStatus()
		mean := min(active.bitrate, enc.bitrateLimit)
		limit := ""
		if mean != active.bitrate {
			limit = fmt.Sprintf(", requested %.1f Mbps; limited by encoder profile/level", float64(active.bitrate)/Mbps)
		}
		log(fmt.Sprintf("encoder: %s [%s %s] (%dx%d@%d, %.1f Mbps%s)", enc.Name, format.codec, chroma, encW, encH, active.fps, float64(mean)/Mbps, limit))
	}
	logEncoder()
	if mode == "desktop" {
		if w == nil {
			log("Sharing the primary display directly. Stop sharing in the host management GUI or close the laptop viewer.")
		} else {
			log("Sharing the primary display directly. Close the host sharing window or laptop viewer to stop.")
		}
	} else if mode == "picker" {
		log("Close the host sharing window or laptop viewer to stop sharing the selected item.")
	}
	out := make([]byte, MaxAU)
	norm := normalizer{codec: format.codec, maxLevel: enc.Level}
	var hdr hdrStream
	var headerRead bool
	ticker := time.NewTicker(time.Second / time.Duration(active.fps))
	defer ticker.Stop()
	// An async hardware MFT often does not issue another input credit until
	// its previous output has been drained. Do not wait an entire frame for it.
	drain := time.NewTicker(drainInterval(active.fps))
	defer drain.Stop()
	resetTickers := func(fps int) {
		ticker.Reset(time.Second / time.Duration(fps))
		drain.Reset(drainInterval(fps))
	}
	begin := time.Now()
	summaryStart := begin
	var emitted, encoderBusy, submitted, reconfigured, reopened uint64
	var sendTime, encodeTime time.Duration
	var frame uint32
	var stalled time.Time
	var keys keyRecovery
	var restarted bool
	errIDRTimeout := errors.New("no IDR after repeated ForceKeyFrame requests")
	install := func(next *transform) {
		reopened++
		if desktop != nil {
			desktop.pacer.pending.clear()
			if desktop.lastGPUTex != nil && !next.supportsZeroCopy(desktop.d3dDevice()) {
				// raw has no copy of the last surface. Restart acquisition for a fresh CPU baseline.
				desktop.lost(time.Now())
			}
		}
		if desktop != nil {
			generation = desktop.generation
		}
		boundDevice = desktop.d3dDevice()
		enc = next
		norm = normalizer{codec: format.codec, maxLevel: next.Level}
		hdr = hdrStream{}
		headerRead = false
		keys = keyRecovery{}
		stalled = time.Time{}
		force.Store(true) // also submit a cached static frame; do not wait for motion
	}
	fallback := func(cause error) error {
		// Only the session layer can negotiate a different codec or chroma.
		if ctl.hdr10() || format.bgra || format.codec == "av1" {
			return cause
		}
		retrySoftware := errors.Is(cause, errIDRTimeout) && !restarted
		if !strings.HasPrefix(enc.Name, "hardware") && !retrySoftware {
			return cause
		}
		tryHardwareMFT := enc.nv != nil
		log(fmt.Sprintf("restarting encoder: %v; trying Windows MFT (hardware=%t)", cause, tryHardwareMFT))
		enc.close()
		next, err := format.openMFT(encW, encH, active.fps, active.bitrate, tryHardwareMFT, level)
		if err != nil && tryHardwareMFT {
			next, err = format.openMFT(encW, encH, active.fps, active.bitrate, false, level)
		}
		if err != nil {
			return fmt.Errorf("Windows encoder fallback: %w", err)
		}
		skipNVENC = true
		softwareOnly = !strings.HasPrefix(next.Name, "hardware")
		active.fps, active.bitrate = next.FPS, next.targetBitrate
		resetTickers(active.fps)
		install(next)
		restarted = true
		logEncoder()
		return nil
	}
	type encoderFailure struct{ error }
	drainEncoder := func() error {
		for {
			poll := time.Now()
			n, ts, err := enc.pop(out)
			encodeTime += time.Since(poll)
			if err != nil {
				return encoderFailure{err}
			}
			if n == 0 {
				return nil
			}
			stalled = time.Time{}
			if !ctl.hdr10() && !headerRead {
				h, e := enc.header()
				if e != nil {
					return encoderFailure{e}
				}
				if e = norm.header(h); e != nil {
					return encoderFailure{e}
				}
				headerRead = true
			}
			var b []byte
			var e error
			var key bool
			if ctl.hdr10() {
				b, e = hdr.sample(format.codec, out[:n], encW, encH, ctl.VideoFormat.MaxAU)
				key = hdr.key
			} else {
				b, e = norm.sample(out[:n])
				key = sourceKeyFrame(format.codec, b)
			}
			if e != nil {
				return encoderFailure{e}
			}
			if len(b) > 0 {
				var tag FrameTag
				var tagged bool
				if desktop != nil {
					var current bool
					tag, current = desktop.outputPicture(ts, key)
					if !current {
						continue
					}
					tagged = tag.Epoch != 0
				}
				if keys.emittedPicture(time.Now(), key) {
					if desktop != nil {
						desktop.pacer.trailing = 2
					}
					restarted = false
				}
				if mode == "pattern" && ctl.Issue != nil {
					tag, tagged = ctl.Issue()
				}
				if tagged {
					if ctl.Geometry != nil {
						g, ok := ctl.Geometry(tag)
						if !ok {
							continue
						}
						b, e = media.AttachSourceGeometryForCodec(format.codec, b, g)
						if e != nil {
							return e
						}
					}
					b, e = AttachFrameTagForCodec(format.codec, b, tag)
					if e != nil {
						return e
					}
					if ctl.hdr10() {
						// The inserted receipt and optional geometry count against
						// the same AU and unit limits as the original picture.
						final := hdr
						if err := final.inspect(format.codec, b, encW, encH, ctl.VideoFormat.MaxAU); err != nil || final.key != key {
							return encoderFailure{errHDRStream}
						}
					}
				}
				if limit := ctl.VideoFormat.MaxAU; limit != 0 && len(b) > int(limit) {
					return errors.New("encoded sample exceeds negotiated AU limit")
				}
				// The MFT returns the monotonic capture timestamp of this AU, in 100 ns units.
				sendStart := time.Now()
				if e = emit(Sample{Data: b, Stamp: uint32(ts * 9 / 1000)}); e != nil {
					return e
				}
				emitted++
				sendTime += time.Since(sendStart)
			}
		}
	}
	submit := func(at time.Time, pixels []byte, key, drainWake bool) error {
		if stalled.IsZero() {
			stalled = time.Now()
		}
		if time.Since(stalled) > 3*time.Second {
			return encoderFailure{errors.New("encoder produced no frames for 3s")}
		}
		if keys.needsRestart() {
			return encoderFailure{errIDRTimeout}
		}
		ts := at.Sub(begin).Nanoseconds() / 100
		ordinaryPixels := desktop != nil && desktop.ready
		var stats *captureStats
		if desktop != nil {
			stats = &desktop.stats
		}
		push := func() (bool, error) {
			// A drained output rechecks desktop eligibility and may suspend capture.
			if ordinaryPixels && !desktop.ready {
				return false, nil
			}
			submit := time.Now()
			var accepted bool
			var err error
			if ordinaryPixels && desktop.lastGPUTex != nil {
				accepted, err = enc.pushSurface(desktop.lastGPUTex, ts, key, stats)
			} else {
				accepted, err = enc.pushCounted(pixels, ts, key, stats)
			}
			encodeTime += time.Since(submit)
			if err != nil {
				return false, encoderFailure{err}
			}
			return accepted, nil
		}
		var accepted bool
		var err error
		if drainWake {
			accepted, err = push()
		} else {
			accepted, err = pushWithDrain(push, drainEncoder)
		}
		if err != nil {
			return err
		}
		if ordinaryPixels && desktop.ready {
			desktop.recordSubmission(at, pixels, key, accepted)
		}
		if !accepted {
			if !ordinaryPixels || desktop.ready {
				encoderBusy++
			}
			return nil
		}
		frame++
		submitted++
		keys.accepted(enc.forceErr, log)
		if desktop != nil {
			desktop.accepted(time.Now(), ts, pixels)
		}
		if enc.nv != nil || enc.gpu != nil {
			return drainEncoder()
		}
		return nil
	}
	capture := func() error {
		now := time.Now()
		if desktop != nil {
			if err := desktop.prepare(now); err != nil {
				return err
			}
		}
		w, h := encW, encH
		if desktop != nil {
			w, h = desktop.width, desktop.height
		}
		resized := w != encW || h != encH
		desired := requested(w, h)
		device := desktop.d3dDevice()
		rebound := enc.supportsZeroCopy(device) && generation != desktop.generation
		deviceChanged := desktop != nil && desktop.cap != nil && !skipNVENC && active.allowHW && (device != boundDevice || rebound)
		if prefs.ready(now, desired) || resized || deviceChanged {
			prefs = preferenceDebounce[settings]{observed: desired}
			rateChanged := desired.fps != active.fps || min(desired.bitrate, enc.bitrateLimit) != min(active.bitrate, enc.bitrateLimit)
			reopen := resized || deviceChanged || desired.allowHW != active.allowHW
			if rateChanged && !reopen {
				ok, err := enc.reconfigure(desired.fps, desired.bitrate)
				reopen = !ok
				if ok {
					reconfigured++
					resetTickers(desired.fps)
					log(fmt.Sprintf("encoder reconfigured: %s @%d, %.1f Mbps", enc.Name, desired.fps, float64(min(desired.bitrate, enc.bitrateLimit))/Mbps))
				} else if err != nil {
					log("encoder reconfigure failed; reopening: " + err.Error())
				}
			}
			if reopen {
				if desired.allowHW != active.allowHW {
					skipNVENC, softwareOnly = false, false
				}
				previousHW := strings.HasPrefix(enc.Name, "hardware")
				enc.close()
				next, err := open(w, h, &desired)
				if err != nil {
					if ctl.hdr10() || format.codec == "av1" {
						return fmt.Errorf("reopen %s encoder: %w", format.codec, err)
					}
					log("encoder rejected requested settings; restoring previous settings: " + err.Error())
					desired = active
					desired.fps = min(active.fps, format.maxFPS(w, h, level))
					desired.allowHW = previousHW
					next, err = open(w, h, &desired)
					if err != nil {
						return fmt.Errorf("restore previous encoder: %w", err)
					}
				}
				if resized {
					encW, encH = w, h
					raw = inputBuffer(w, h)
				}
				install(next)
				resetTickers(desired.fps)
				restarted = false
			}
			active = desired
			if reopen {
				logEncoder()
			} else {
				publishStatus()
			}
		}
		key := keys.request(now, force.Swap(false))
		var due bool
		var err error
		if desktop != nil {
			timeout := dxgiAcquireTimeoutMs(active.fps)
			if desktop.verifySelection == nil && enc.supportsZeroCopy(desktop.d3dDevice()) {
				due, err = desktop.nextSurface(now, timeout, raw, key)
			} else {
				due, err = desktop.nextFrame(now, timeout, raw, key, false)
			}
			publishStatus()
			if desktop.forceIDR {
				keys = keyRecovery{} // old attempts and outputs belong to the preceding capture
				key = keys.request(now, true)
				desktop.forceIDR = false
			}
		} else {
			if format.bgra {
				// Full-chroma synthetic source with moving one-pixel red/blue stripes.
				for i := 0; i < len(raw); i += 4 {
					v := byte((uint32(i/4)+frame)&1) * 255
					raw[i], raw[i+1], raw[i+2], raw[i+3] = v, 0, 255-v, 255
				}
			} else {
				pattern(raw, frame)
			}
			due = true
		}
		if err != nil {
			return err
		}
		if !due {
			return nil // still drain the encoder
		}
		if desktop != nil && len(desktop.pacer.pending.pixels) != 0 {
			p := &desktop.pacer.pending
			return submit(p.at, p.pixels, key || p.key, false)
		}
		return submit(now, raw, key, false)
	}
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case scheduled := <-ticker.C:
			if desktop != nil {
				late := time.Since(scheduled)
				if late >= time.Second/time.Duration(active.fps) {
					desktop.stats.wakeLate++
				}
				desktop.stats.maxWake = max(desktop.stats.maxWake, late)
			}
			err = encoderTick(drainEncoder, capture)
		case <-drain.C:
			err = drainEncoder()
			if err == nil && desktop != nil {
				now := time.Now()
				var p *pendingCapture
				p, err = desktop.pendingOnDrain(now, encW, encH, enc.hasInputCredit)
				if err == nil && p != nil {
					key := keys.request(now, force.Swap(false))
					err = submit(p.at, p.pixels, key || p.key, true)
				}
			}
		}
		if failure, ok := err.(encoderFailure); ok {
			err = fallback(failure.error)
		}
		if err != nil {
			return err
		}
		if now := time.Now(); desktop != nil && now.Sub(summaryStart) >= 5*time.Second {
			s := &desktop.stats
			seconds := now.Sub(summaryStart).Seconds()
			log(fmt.Sprintf("capture stats (%s): emitted=%d enc_busy=%d path=%s dxgi-vp=%d dxgi-cpu=%d gdi-dib=%d wgc-vp=%d wgc-cpu=%d skips=%d avg_grab=%.2fms avg_encode=%.2fms avg_send=%.2fms "+
				"grabs=%d wake_late=%d max_wake=%.2fms dxgi_timeout=%d dxgi_accum=%d chg=%d eq=%d chg_due=%d chg_acc=%d chg_busy=%d trl_due=%d trl_acc=%d trl_busy=%d no_credit=%d not_accepting=%d zc=%d "+
				"target_fps=%d grab_hz=%.2f submitted_fps=%.2f emitted_fps=%.2f reconfigured=%d reopened=%d",
				now.Sub(summaryStart).Round(time.Second), emitted, encoderBusy, desktop.path,
				s.frames[CaptureDXGIVP], s.frames[CaptureDXGICPU], s.frames[CaptureGDIDIB], s.frames[CaptureWGCVP], s.frames[CaptureWGCCPU], s.skips,
				float64(s.grabNs)/float64(max(1, s.grabs))/1e6, float64(encodeTime)/float64(max(1, emitted))/1e6, float64(sendTime)/float64(max(1, emitted))/1e6,
				s.grabs, s.wakeLate, float64(s.maxWake)/1e6, s.dxgiTimeout, s.dxgiAccum, s.changed, s.equal,
				s.changedInputs.due, s.changedInputs.accepted, s.changedInputs.busy, s.repeatInputs.due, s.repeatInputs.accepted, s.repeatInputs.busy, s.noCredit, s.notAccepting, s.zeroCopy,
				active.fps, float64(s.grabs)/seconds, float64(submitted)/seconds, float64(emitted)/seconds, reconfigured, reopened))
			desktop.stats = captureStats{}
			submitted, reconfigured, reopened = 0, 0, 0
			summaryStart, emitted, encoderBusy, encodeTime, sendTime = now, 0, 0, 0, 0
		}
	}
}

// Direct desktop sharing can use a managing UI or run under the headless daemon.
func sourceNeedsWindow(mode string, ctl SourceControl) (bool, error) {
	if mode != "desktop" {
		return mode == "picker", nil
	}
	if ctl.HostControlsAvailable != nil && ctl.HostControlsAvailable() {
		return false, nil
	}
	if ctl.HeadlessDesktop {
		// Daemon shutdown can precede cancellation of the media goroutine.
		return false, ErrWindowClosed
	}
	return true, nil
}

// Only a direct desktop capture can reach here without a window. Reuse the
// startup policy: if a window would now be required, stop rather than sharing
// without one. A standalone or picker window remains authoritative once open.
func checkHostControls(w *window, ctl SourceControl) error {
	if w == nil && (ctl.HostControlsAvailable == nil || !ctl.HostControlsAvailable()) {
		return fmt.Errorf("host management controls unavailable: %w", ErrWindowClosed)
	}
	return nil
}

type retainedSelection struct{ *capture }

// Release the active WGC session/pool; the picker item remains owned by runSource.
func (p retainedSelection) close() { p.suspendSelected() }

func errPrimary() error {
	return fmt.Errorf("%w: desktop control requires a verified, unchanged primary display on the ordinary desktop; with the picker, select the only active display and keep the sharing window visible", ErrSelectionRequired)
}

const (
	visibilityInterval     = input.HeartbeatInterval / 4
	inputTimeoutForPicture = input.InputTimeout / 2
)

// Sink supplies decoded bytes to its pixel consumer even when a viewer is open.
func Sink(ctx context.Context, visible bool, input <-chan Sample, onFrame FrameFunc, log LogFunc) error {
	return SinkWithControl(ctx, visible, input, SinkControl{Frame: func(b []byte, shown bool, _ FrameTag, _ bool) error { onFrame(b, shown); return nil }}, log)
}
func SinkWithControl(ctx context.Context, visible bool, samples <-chan Sample, ctl SinkControl, log LogFunc) error {
	return runSink(ctx, visible, samples, ctl, log, openViewer)
}

func runSink(ctx context.Context, visible bool, samples <-chan Sample, ctl SinkControl, log LogFunc, viewer func(ViewerMode) (*window, error)) error {
	if e := start(); e != nil {
		return e
	}
	defer stop()
	var e error
	var w *window
	type revealRequest struct {
		ctx    context.Context
		result chan bool
	}
	var viewerMuted bool
	var reveals chan revealRequest // nil unless this sink owns a visible viewer
	if visible {
		w, e = viewer(ctl.Mode)
		if e != nil {
			return e
		}
		defer w.close()
		if ctl.AudioEnabled {
			viewerMuted = ctl.AudioMuted != nil && ctl.AudioMuted.Load()
			w.syncAudioMute(viewerMuted)
		}
		if ctl.Window != nil {
			reveals = make(chan revealRequest)
			closed := make(chan struct{})
			ctl.Window(func(c context.Context) bool {
				req := revealRequest{c, make(chan bool, 1)}
				select {
				case reveals <- req:
				case <-closed:
					return false
				case <-c.Done():
					return false
				}
				select {
				case ok := <-req.result:
					return ok
				case <-closed:
					return false
				case <-c.Done():
					return false
				}
			})
			defer func() { close(closed); ctl.Window(nil) }()
		}
		if ctl.KeyboardActive != nil && ctl.Mode != ViewerReadOnly {
			w.configureKeyboard()
		}
	}
	var fileHandle cgo.Handle
	if w != nil && ctl.Mode != ViewerReadOnly && ctl.Files != nil && ctl.FilesEnabled != nil {
		fileHandle = cgo.NewHandle(viewerFilesFunc(ctl.Files))
		defer func() { w.fileActions(0); fileHandle.Delete() }()
	}
	var fileEnabled bool
	var dec *transform
	presentation := "no viewer"
	if w != nil {
		presentation = "pixel callback"
		if ctl.MetadataOnly {
			dec, e = w.surfaceDecoder()
			if e != nil {
				presentation = e.Error()
				if err := w.recoverDevice(); err != nil {
					return err
				}
			} else {
				presentation = "shared D3D11 device"
			}
		}
	}
	if dec == nil {
		dec, e = codec(false)
		if e != nil {
			return e
		}
	}
	log(fmt.Sprintf("decoder: %s; zero-copy=%t (%s)", dec.Name, dec.surfaceMode, presentation))
	var previousReads uint64
	defer func() {
		if w != nil {
			w.retireSurface()
			stats := w.stats(previousReads + dec.stagingReads())
			log(fmt.Sprintf("viewer transfers: %+v", stats))
			if ctl.ViewerStats != nil {
				ctl.ViewerStats(stats)
			}
		}
		dec.close()
	}()
	var raw []byte // allocated on the byte decoder's first size probe
	// Cursor snapshots are immutable and comparable. Only this locked HWND
	// thread mutates handles; network callbacks never call user32.
	var lastCursor input.CursorView
	syncCursor := func() {
		if w != nil && ctl.Cursor != nil {
			v := ctl.Cursor()
			if v != lastCursor {
				w.setCursor(v)
				lastCursor = v
			} else {
				w.refreshCursor()
			}
		}
	}
	var frameW, frameH int
	var shownPixels []byte // last tagged presentation; aliases the sink-owned decoder buffer
	var receipt bool       // only a newly decoded, visible, tagged output can set this
	var nextVisibility time.Time
	// Incoming AUs wake the select directly. The idle tick services Win32
	// messages and delayed MFT output when the sender is quiet.
	tick := time.NewTicker(8 * time.Millisecond)
	defer tick.Stop()
	var pending Sample
	var receipts frameReceipts
	var pendingTag FrameTag
	var hasTag, registered bool
	var prev uint32
	var ts int64
	var started, waitKey, warnedHook bool
	var stalled time.Time
	loseReceipt := func() error {
		shownPixels = nil
		if receipt {
			receipt = false
			w.captureKeyboard(false)
			return ctl.Visibility(false)
		}
		return nil
	}
	retirePicture := func() error {
		if w != nil && w.hasSurface {
			w.retireSurface()
		}
		return loseReceipt()
	}
	fallback := func(cause error) error {
		if err := retirePicture(); err != nil {
			return err
		}
		if !strings.HasPrefix(dec.Name, "hardware") {
			return cause
		}
		log("hardware decoder unavailable: " + cause.Error() + "; waiting for an IDR on Windows software decoder")
		soft, err := openCodec(false, false)
		if err != nil {
			return fmt.Errorf("software decoder fallback: %w", err)
		}
		previousReads += dec.stagingReads()
		dec.close()
		dec = soft
		if w != nil {
			if err := w.recoverDevice(); err != nil {
				return err
			}
		}
		receipts = frameReceipts{}
		registered = false
		log("decoder: " + dec.Name)
		stalled = time.Time{}
		waitKey = true
		if ctl.RequestKey != nil {
			ctl.RequestKey()
		}
		return nil
	}
	for {
		var ch <-chan Sample
		if pending.Data == nil {
			ch = samples
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case req := <-reveals:
			req.result <- req.ctx.Err() == nil && ctx.Err() == nil && w.alive() && w.reveal()
		case s, ok := <-ch:
			if !ok {
				return errors.New("video input closed")
			}
			pending = s
			registered = false
			if ctl.Mode != ViewerReadOnly {
				pending.Data, pendingTag, hasTag, e = ExtractFrameTag(s.Data)
				if e != nil {
					return e
				}
				if len(pending.Data) == 0 {
					return errFrameTag
				}
				if hasTag && ctl.TagReceived != nil {
					ctl.TagReceived()
				}
				// An untagged stream is read-only. Do not renew a cached grant
				// while the decoder is still working through older outputs.
				if !hasTag && w != nil {
					receipts = frameReceipts{}
					if err := retirePicture(); err != nil {
						return err
					}
				}
			}
			if !started {
				started = true
			} else {
				ts += max(1, int64(s.Stamp-prev)*10000000/90000)
			}
			prev = s.Stamp
		case <-tick.C:
		}
		if w != nil && ctl.KeyboardActive != nil {
			active := ctl.KeyboardActive()
			if !active {
				shownPixels = nil
				receipt = false
			}
			if !w.captureKeyboard(active) && !warnedHook {
				log("keyboard hook unavailable; using window key messages")
				warnedHook = true
			}
		}
		if w != nil && !w.alive() {
			return ErrWindowClosed
		}
		hasSurface := w != nil && w.hasSurface
		if (hasSurface && w.needsRepaint()) || ((hasSurface || shownPixels != nil) && !time.Now().Before(nextVisibility)) {
			var shown bool
			var err error
			if hasSurface {
				shown, err = w.recheckSurface()
			} else {
				shown, err = w.recheckPresented(shownPixels, frameW, frameH)
			}
			if err != nil {
				if !hasSurface {
					return err
				}
				if err := fallback(err); err != nil {
					return err
				}
				continue
			}
			if !shown {
				if err := loseReceipt(); err != nil {
					return err
				}
			} else if receipt {
				if err := ctl.Visibility(true); err != nil {
					return err
				}
			}
			nextVisibility = time.Now().Add(visibilityInterval)
		}
		if w != nil {
			if fileHandle != 0 {
				if enabled := ctl.FilesEnabled(); enabled != fileEnabled {
					fileEnabled = enabled
					if enabled {
						w.fileActions(fileHandle)
					} else {
						w.fileActions(0)
					}
				}
			}
			if ctl.AudioEnabled && ctl.AudioMuted != nil {
				if muted := ctl.AudioMuted.Load(); muted != viewerMuted {
					viewerMuted = muted
					w.syncAudioMute(muted)
				}
			}
			if err := w.drain(func(v ViewerEvent) error {
				if v.ToggleAudioMute {
					if ctl.OnToggleAudioMute != nil {
						viewerMuted = ctl.OnToggleAudioMute()
						w.syncAudioMute(viewerMuted)
					}
					return nil
				}
				if v.BitrateStep != nil {
					if ctl.BitrateStep != nil {
						ctl.BitrateStep(*v.BitrateStep)
					}
					return nil
				}
				if ctl.Event != nil {
					return ctl.Event(v)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		syncCursor()
		if pending.Data != nil {
			key := Keyframe(pending.Data)
			if waitKey {
				if !key {
					pending = Sample{}
					continue
				}
				// A fresh MFT can timestamp its first output at zero. Start
				// its receipt timeline at the IDR actually submitted to it.
				ts = 0
				waitKey = false
			}
			if stalled.IsZero() {
				stalled = time.Now()
			}
			// Unlike a quiet source, new input with no decoder output is a stall.
			if time.Since(stalled) >= inputTimeoutForPicture {
				if err := retirePicture(); err != nil {
					return err
				}
			}
			if time.Since(stalled) > 3*time.Second {
				if err := fallback(errors.New("decoder produced no frames for 3s")); err != nil {
					return err
				}
				continue
			}
			if hasTag && !registered {
				registered = true
				receipts.put(ts, pendingTag)
			}
			ok, e := dec.push(pending.Data, ts, key)
			if e != nil {
				if e = fallback(e); e != nil {
					return e
				}
				continue
			}
			if ok {
				pending = Sample{}
			}
		}
		for {
			var lease surfaceLease
			f, e := dec.readFrame(raw, &lease)
			if e != nil {
				if e = fallback(e); e != nil {
					return e
				}
				break
			}
			if f.needSpace {
				raw = make([]byte, f.n)
				continue
			}
			if f.n == 0 {
				break
			}
			if f.w != frameW || f.h != frameH {
				frameW, frameH = f.w, f.h
				log(fmt.Sprintf("decoder format: %dx%d (DXGI surface=%t)", frameW, frameH, f.surface))
			}
			stalled = time.Time{}
			shown := false
			tag, ok := receipts.take(f.ts)
			var pixels []byte
			if dec.surfaceMode {
				shown, e = w.presentSurface(&lease, tag)
				if e != nil {
					if err := fallback(e); err != nil {
						return err
					}
					break
				}
				if !ok && ctl.Mode != ViewerReadOnly {
					w.retireSurface()
				}
			} else {
				pixels = raw[:f.n]
			}
			if pixels != nil && w != nil {
				shown, e = w.present(pixels, frameW, frameH)
				if e != nil {
					return e
				}
			}
			if w != nil && ctl.Visibility != nil {
				receipt = shown && ok
				if receipt {
					shownPixels = pixels
					nextVisibility = time.Now().Add(visibilityInterval)
				} else {
					shownPixels = nil
					w.captureKeyboard(false)
				}
			}
			if err := ctl.Frame(pixels, shown, tag, ok); err != nil {
				return err
			}
			syncCursor()
		}
	}
}
