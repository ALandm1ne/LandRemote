//go:build windows && cgo

package winmedia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

func ordinaryClassifier(active *bool) func() (hostaccess.Desktop, string) {
	return func() (hostaccess.Desktop, string) {
		if *active {
			return hostaccess.UserDesktop, ""
		}
		return hostaccess.Unknown, "synthetic"
	}
}

// Supplies only synthetic NV12. No test opens a monitor or picker.
type syntheticDesktop struct {
	w, h     int
	pixel    byte
	loss     bool
	onGrab   func()
	closed   int
	excluded bool
}

func (c *syntheticDesktop) beginCapture(exclude bool) (input.CursorOwner, error) {
	c.excluded = exclude
	if exclude {
		return input.CursorSeparate, nil
	}
	return input.CursorInVideo, nil
}
func (c *syntheticDesktop) frameSize() (int, int) { return c.w, c.h }
func (c *syntheticDesktop) geometry() (input.Rect, bool) {
	return input.Rect{Width: int32(c.w), Height: int32(c.h)}, true
}
func (c *syntheticDesktop) grab(raw []byte, w, h int) (bool, error) {
	if c.onGrab != nil {
		c.onGrab()
	}
	if c.loss {
		return false, ErrCaptureLost
	}
	if w != c.w || h != c.h || len(raw) != FrameBytes(w, h) {
		return false, fmt.Errorf("wrong synthetic buffer %dx%d", w, h)
	}
	for i := range raw {
		raw[i] = c.pixel
	}
	return true, nil
}
func (c *syntheticDesktop) includeCursor() error { c.excluded = false; return nil }
func (c *syntheticDesktop) close()               { c.closed++ }
func (c *syntheticDesktop) backendName() string  { return "synthetic" }

func TestDesktopCursorFallback(t *testing.T) {
	for _, beforeReady := range []bool{false, true} {
		for _, useDesktop := range []bool{false, true} {
			t.Run(fmt.Sprintf("beforeReady=%t/SelectedDesktop=%t", beforeReady, useDesktop), func(t *testing.T) {
				c := &captureWithStats{fixtureCapture: &fixtureCapture{fresh: true}}
				d := c.source(SourceControl{Mode: ViewerControlSim})
				d.cap, d.owner = c, input.CursorSeparate
				defer d.close()
				var owners []input.CursorOwner
				selected := func(r input.Rect, owner input.CursorOwner) error {
					if r != (input.Rect{Width: 2, Height: 2}) {
						t.Fatalf("unexpected geometry %+v", r)
					}
					owners = append(owners, owner)
					return nil
				}
				if useDesktop {
					d.ctl.SelectedDesktop = func(kind hostaccess.Desktop, r input.Rect, owner input.CursorOwner) error {
						if kind != hostaccess.UserDesktop {
							t.Fatalf("unexpected desktop %v", kind)
						}
						return selected(r, owner)
					}
				} else {
					d.ctl.Selected = selected
				}
				logs := 0
				d.log = func(s string) {
					if strings.HasPrefix(s, "capture cursor:") {
						logs++
					}
				}
				raw := make([]byte, FrameBytes(2, 2))
				next := func() bool {
					t.Helper()
					due, err := d.next(time.Now(), raw, false)
					if err != nil {
						t.Fatal(err)
					}
					return due
				}
				want := []input.CursorOwner{input.CursorInVideo}
				if !beforeReady {
					next()
					d.forceIDR, d.waitIDR = false, false
					d.tags.put(1, FrameTag{Epoch: 1})
					c.stats.cursorInVideo, c.fresh = true, false
					next()
					if d.owner != input.CursorSeparate || len(owners) != 1 {
						t.Fatal("changed policy without a fresh frame")
					}
					want = append([]input.CursorOwner{input.CursorSeparate}, want...)
				}
				c.stats.cursorInVideo, c.fresh = true, true
				if !next() || !d.ready || !d.forceIDR || !d.waitIDR || d.owner != input.CursorInVideo {
					t.Fatal("missing in-video selection or IDR boundary")
				}
				if _, ok := d.tags.take(1); ok {
					t.Fatal("old cursor epoch survived transition")
				}
				next()
				if !slices.Equal(owners, want) || logs != 1 {
					t.Fatalf("owners=%v want=%v cursor logs=%d", owners, want, logs)
				}
			})
		}
	}
}

type desktopSurfaceFixture struct {
	fixtureCapture
	stats      captureStats
	recoveries int
	grabErr    error
}

func (c *desktopSurfaceFixture) source(ctl SourceControl) *desktopSource {
	d := c.fixtureCapture.source(ctl)
	d.cap, d.owner = c, input.CursorSeparate
	return d
}

func (c *desktopSurfaceFixture) d3dDevice() unsafe.Pointer { return unsafe.Pointer(c) }

func (c *desktopSurfaceFixture) grabSurface(raw []byte, w, h, _ int, wantGPU bool) (bool, unsafe.Pointer, error) {
	if c.grabErr != nil {
		return false, nil, c.grabErr
	}
	if c.fresh && wantGPU {
		return true, unsafe.Pointer(c), nil
	}
	fresh, err := c.grab(raw, w, h)
	return fresh, nil, err
}

func (c *desktopSurfaceFixture) takeStats() captureStats { return c.stats }

func (c *desktopSurfaceFixture) takeRecoveries() int {
	n := c.recoveries
	c.recoveries = 0
	return n
}

func tickDesktopSurface(t *testing.T, d *desktopSource, at time.Time, raw []byte, wantDue bool) {
	t.Helper()
	if due, err := d.nextSurface(at, 4, raw, true); err != nil || due != wantDue {
		t.Fatalf("frame due=%t, want %t, err=%v", due, wantDue, err)
	}
}

func TestDesktopSourceStaticRefinement(t *testing.T) {
	for _, event := range []string{"quiet", "motion", "busy", "key", "transition", "loss", "login"} {
		t.Run(event, func(t *testing.T) {
			c := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}}
			d := c.source(SourceControl{Mode: ViewerControlSim})
			defer d.close()
			d.ready = true // ordinary motion after the initial IDR
			if event == "login" {
				d.capturedDesktop = hostaccess.LoginScreen
				d.observeDesktop = func() (hostaccess.Desktop, string) { return hostaccess.LoginScreen, "" }
				d.allowLogin = func() bool { return true }
			}
			start := time.Unix(100, 0)
			raw := make([]byte, FrameBytes(2, 2))
			tick := func(ms int, key, wantDue, accept bool) {
				t.Helper()
				at := start.Add(time.Duration(ms) * time.Millisecond)
				due, err := d.next(at, raw, key)
				if err != nil || due != wantDue {
					t.Fatalf("at %d ms due=%t want=%t err=%v", ms, due, wantDue, err)
				}
				if due && d.ready {
					d.recordSubmission(at, raw, key, accept)
				}
				if accept {
					d.accepted(at, int64(ms), raw)
				}
			}
			checkDeadline := func(ms int) {
				t.Helper()
				var want time.Time
				if ms != 0 {
					want = start.Add(time.Duration(ms) * time.Millisecond)
				}
				if d.refinePending != (ms != 0) || !d.refineDue.Equal(want) {
					t.Fatalf("pending=%t deadline=%v want=%v", d.refinePending, d.refineDue, want)
				}
			}
			tick(0, false, true, true)
			c.fresh = false
			tick(16, false, true, true)
			if event == "login" {
				checkDeadline(0)
				tick(32, false, true, true) // login retains both fast repeats
				tick(140, false, false, false)
				return
			}
			checkDeadline(140)
			tick(32, false, false, false)
			switch event {
			case "quiet":
				tick(139, false, false, false)
				tick(140, false, true, true)
				checkDeadline(0)
				tick(339, false, false, false)
				tick(340, false, true, true) // unchanged 200 ms keepalive
			case "motion":
				c.fresh = true
				raw[1]++
				tick(50, false, true, false) // even rejected motion cancels
				checkDeadline(0)
				tick(51, false, true, true)
				checkDeadline(191)
				tick(67, false, true, true)
				tick(140, false, false, false)
				tick(190, false, false, false)
				tick(191, false, true, true)
			case "busy":
				tick(140, false, true, false)
				checkDeadline(140)
				tick(156, false, true, true)
				tick(172, false, false, false)
				if d.stats.repeatInputs != (inputCounts{3, 2, 1}) {
					t.Fatal(d.stats.repeatInputs)
				}
			case "key":
				tick(50, true, true, true)
				tick(140, false, false, false)
			case "transition":
				d.transition()
			case "loss":
				c.grabErr = ErrCaptureLost
				tick(50, false, true, true)
				if d.ready || raw[0] != 24 {
					t.Fatal("expected neutral placeholder")
				}
			}
			checkDeadline(0)
		})
	}
}

func TestDesktopSourceCPURecoveryHoldsFrame(t *testing.T) {
	c := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}}
	d := c.source(SourceControl{})
	defer d.close()
	d.ready = true
	start := time.Unix(100, 0)
	raw := make([]byte, FrameBytes(2, 2))
	if due, err := d.next(start, raw, false); err != nil || !due {
		t.Fatal(due, err)
	}
	d.accepted(start, 1, raw)
	if !d.refinePending {
		t.Fatal("expected pending refinement")
	}
	// Simulate readback overwriting raw before ReleaseFrame reports access loss.
	raw[0] = 231
	c.fresh = false
	d.pacer.pending.retain(raw, start, true)
	recoveredAt := start.Add(10 * time.Millisecond)
	for _, ms := range []int{0, 140, 240, 1999} {
		c.recoveries = 1
		at := recoveredAt.Add(time.Duration(ms) * time.Millisecond)
		if due, err := d.next(at, raw, ms == 0); due || err != nil {
			t.Fatalf("at %d ms submitted invalid CPU pixels: due=%t err=%v", ms, due, err)
		}
		if !d.awaitFresh || d.awaitFreshSince != recoveredAt || len(d.pacer.pending.pixels) != 0 ||
			d.refinePending || !d.refineDue.IsZero() {
			t.Fatal("recovery kept stale work or extended the deadline")
		}
	}
	c.fresh = true
	if due, err := d.next(recoveredAt.Add(freshWaitTimeout), raw, false); !due || err != nil ||
		d.awaitFresh || raw[0] != 42 {
		t.Fatalf("verified CPU pixels did not resume delivery: due=%t err=%v", due, err)
	}
}

func TestDesktopDXGIRecoveryHoldsFrame(t *testing.T) {
	for _, finish := range []string{"fresh", "timeout", "desktop switch"} {
		t.Run(finish, func(t *testing.T) {
			c := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}}
			ordinary := true
			var suspends, selections int
			d := c.source(SourceControl{
				Mode: ViewerControlSim,
				Selected: func(input.Rect, input.CursorOwner) error {
					selections++
					return nil
				},
				Suspended: func() { suspends++ },
			})
			defer d.close()
			d.observeDesktop = ordinaryClassifier(&ordinary)
			now := time.Now()
			stale := bytes.Repeat([]byte{201}, FrameBytes(2, 2))
			raw := bytes.Clone(stale)
			tickDesktopSurface(t, d, now, raw, true)
			d.accepted(now, 1, raw)
			d.forceIDR, d.waitIDR = false, false
			d.pacer.pending.retain(raw, now, true)
			c.fresh, c.recoveries = false, 1
			recoveredAt := now.Add(time.Millisecond)
			tickDesktopSurface(t, d, recoveredAt, raw, false)
			tickDesktopSurface(t, d, recoveredAt.Add(1999*time.Millisecond), raw, false)
			if !d.ready || d.paused || suspends != 0 || selections != 1 || !d.awaitFresh ||
				d.awaitFreshSince != recoveredAt || d.lastGPUTex != nil || !bytes.Equal(raw, stale) {
				t.Fatal("in-place recovery changed control state or emitted a replacement picture")
			}
			if p, err := d.pendingOnDrain(recoveredAt, 2, 2, func() bool { return true }); p != nil || err != nil {
				t.Fatalf("recovery retained pending pixels: %v, %v", p, err)
			}

			switch finish {
			case "fresh":
				c.fresh = true
				tickDesktopSurface(t, d, recoveredAt.Add(2*time.Second), raw, true)
				if d.awaitFresh || !d.awaitFreshSince.IsZero() || d.lastGPUTex != unsafe.Pointer(c) ||
					!d.ready || d.paused || suspends != 0 || selections != 1 || d.forceIDR {
					t.Fatal("fresh capture did not resume under the existing selection")
				}
			case "timeout":
				tickDesktopSurface(t, d, recoveredAt.Add(2*time.Second), raw, true)
				if d.lastPauseReason != "dxgi recovery timeout" {
					t.Fatalf("unexpected pause reason %q", d.lastPauseReason)
				}
			case "desktop switch":
				ordinary = false
				tickDesktopSurface(t, d, recoveredAt.Add(1999*time.Millisecond), raw, true)
				if !strings.HasPrefix(d.lastPauseReason, "desktop changed") {
					t.Fatalf("unexpected pause reason %q", d.lastPauseReason)
				}
			}
			if finish != "fresh" && (d.ready || !d.paused || d.awaitFresh || !d.awaitFreshSince.IsZero() ||
				d.cap != nil || c.closed != 1 || suspends != 1 || raw[0] != 24 || raw[4] != 128) {
				t.Fatal("desktop loss did not replace the held picture and suspend control")
			}
		})
	}
}

func TestDesktopWGCCursorProbe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ready    bool
		fallback bool
		grabErr  error
	}{
		{name: "first frame"},
		{name: "established capture", ready: true},
		{name: "first frame timeout", ready: true, fallback: true},
		{name: "grab error", ready: true, fallback: true, grabErr: errors.New("synthetic WGC failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			dxgi := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}}
			wgc := &desktopSurfaceFixture{
				fixtureCapture: fixtureCapture{syntheticDesktop: syntheticDesktop{w: 2, h: 2}},
				stats:          captureStats{path: CaptureWGCVP},
			}
			var owners []input.CursorOwner
			var suspends, probes int
			d := dxgi.source(SourceControl{
				Mode:                  ViewerControlSim,
				HostControlsAvailable: func() bool { return true },
				SelectedDesktop: func(kind hostaccess.Desktop, rect input.Rect, owner input.CursorOwner) error {
					if kind != hostaccess.UserDesktop || rect != (input.Rect{Width: 2, Height: 2}) {
						t.Fatalf("selected desktop %v, geometry %+v", kind, rect)
					}
					owners = append(owners, owner)
					return nil
				},
				Suspended: func() { suspends++ },
			})
			defer d.close()
			var logs []string
			d.log = func(s string) { logs = append(logs, s) }
			d.openWGC = func(bind bool) (desktopCapture, error) {
				if !bind {
					t.Fatal("headless WGC probe did not bind the desktop")
				}
				probes++
				return wgc, nil
			}
			stale := bytes.Repeat([]byte{201}, FrameBytes(2, 2))
			raw := bytes.Clone(stale)
			now := time.Now()
			if tc.ready {
				tickDesktopSurface(t, d, now, raw, true)
				d.pacer.pending.retain(raw, now, true)
			}
			d.forceIDR, d.waitIDR = false, false
			d.tags.put(1, FrameTag{Epoch: 1})
			before := d.generation
			dxgi.stats = captureStats{cursorInVideo: true, path: CaptureGDIDIB}
			probedAt := now.Add(time.Millisecond)
			tickDesktopSurface(t, d, probedAt, raw, false)
			tickDesktopSurface(t, d, probedAt.Add(time.Second), raw, false)
			if probes != 1 || d.cap != wgc || dxgi.closed != 1 || !wgc.excluded || d.generation != before+1 ||
				d.path != CaptureUnknown || d.lastGPUTex != nil || len(d.pacer.pending.pixels) != 0 ||
				!d.wgcProbeActive || !d.awaitFresh || d.awaitFreshSince != probedAt ||
				d.owner != input.CursorSeparate || d.ready != tc.ready || suspends != 0 || !bytes.Equal(raw, stale) {
				t.Fatal("WGC probe did not hold the picture and preserve cursor ownership")
			}
			if !tc.fallback {
				wgc.fresh = true
				tickDesktopSurface(t, d, probedAt.Add(2*time.Second), raw, true)
				want := []input.CursorOwner{input.CursorSeparate}
				if tc.ready {
					want = append(want, input.CursorSeparate)
				}
				readyLogs := 0
				for _, line := range logs {
					if line == "capture [user-desktop]: first frame ready" {
						readyLogs++
					}
				}
				if !slices.Equal(owners, want) || !d.ready || d.wgcProbeActive || d.wgcCursorFailed ||
					d.awaitFresh || !d.awaitFreshSince.IsZero() || !d.firstFrameLogged || d.path != CaptureWGCVP ||
					d.lastGPUTex != unsafe.Pointer(wgc) || suspends != 0 || !d.forceIDR || !d.waitIDR || readyLogs != len(want) {
					t.Fatal("first WGC frame did not complete the separate-cursor transition")
				}
				if _, ok := d.tags.take(1); ok {
					t.Fatal("old cursor receipt survived the WGC transition")
				}
				return
			}

			wgc.grabErr = tc.grabErr
			failedAt := probedAt.Add(2 * time.Second)
			if tc.grabErr != nil {
				failedAt = probedAt.Add(1500 * time.Millisecond)
			}
			tickDesktopSurface(t, d, failedAt, raw, true)
			if !d.wgcCursorFailed || d.wgcProbeActive || d.awaitFresh || d.ready || !d.paused ||
				d.cap != nil || wgc.closed != 1 || suspends != 1 || raw[0] != 24 ||
				!slices.Contains(logs, "capture cursor: WGC produced no frame; falling back to DXGI in-video cursor") {
				t.Fatal("WGC failure did not fall back through the capture-loss path")
			}
			reopened := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{
				syntheticDesktop: syntheticDesktop{w: 2, h: 2}, fresh: true,
			}, stats: captureStats{cursorInVideo: true}}
			d.open = func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return reopened, nil }
			now = failedAt.Add(time.Second)
			if err := d.prepare(now); err != nil {
				t.Fatal(err)
			}
			tickDesktopSurface(t, d, now, raw, true)
			if probes != 1 || d.cap != reopened || !d.ready || d.owner != input.CursorInVideo ||
				!slices.Equal(owners, []input.CursorOwner{input.CursorSeparate, input.CursorInVideo}) {
				t.Fatalf("DXGI fallback did not continue with in-video cursor: probes=%d, owners=%v", probes, owners)
			}
		})
	}
}

func TestDesktopWGCStallAfterInput(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dxgi := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}, stats: captureStats{cursorInVideo: true}}
	wgc := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{syntheticDesktop: syntheticDesktop{w: 2, h: 2}, fresh: true},
		stats: captureStats{path: CaptureWGCVP}}
	var activity time.Time
	var owners []input.CursorOwner
	var suspends int
	d := dxgi.source(SourceControl{
		Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
		InputActivity: func() time.Time { return activity },
		Suspended:     func() { suspends++ },
		Selected: func(_ input.Rect, owner input.CursorOwner) error {
			owners = append(owners, owner)
			return nil
		},
	})
	defer d.close()
	d.stall.wgcTimeout = 20 * time.Millisecond
	d.openWGC = func(bool) (desktopCapture, error) { return wgc, nil }
	raw := make([]byte, FrameBytes(2, 2))
	now := time.Now()
	tickDesktopSurface(t, d, now, raw, false)
	tickDesktopSurface(t, d, now.Add(time.Millisecond), raw, true)
	d.accepted(now.Add(time.Millisecond), 1, raw)
	wgc.fresh = false
	// Cached keepalives do not advance native freshness, and idle time
	// before the first input does not consume the recovery budget.
	idle := now.Add(time.Hour)
	if due, err := d.nextSurface(idle, 0, raw, false); !due || err != nil {
		t.Fatal("missing idle keepalive", err)
	}
	d.accepted(idle, 2, raw)
	if d.cap != wgc || d.stall.lastFresh != now.Add(time.Millisecond) || suspends != 0 {
		t.Fatal("idle desktop changed capture or native freshness")
	}
	activity = idle.Add(time.Millisecond)
	tickDesktopSurface(t, d, activity, raw, true)
	wgc.fresh = true
	tickDesktopSurface(t, d, activity.Add(d.stall.wgcTimeout), raw, true)
	wgc.fresh = false
	tickDesktopSurface(t, d, idle.Add(time.Minute), raw, true)
	first := idle.Add(2 * time.Minute)
	activity = first
	tickDesktopSurface(t, d, first, raw, true)
	activity = first.Add(d.stall.wgcTimeout - time.Millisecond)
	tickDesktopSurface(t, d, activity, raw, true)
	if d.cap != wgc || !d.ready || d.wgcProbeActive || suspends != 0 {
		t.Fatal("premature WGC fallback")
	}
	tickDesktopSurface(t, d, first.Add(d.stall.wgcTimeout), raw, true)
	if !d.wgcCursorFailed || d.cap != nil || d.ready || !d.paused || d.awaitFresh || d.lastGPUTex != nil ||
		wgc.closed != 1 || suspends != 1 || raw[0] != 24 {
		t.Fatal("stalled WGC did not suspend and discard stale pixels")
	}
	if _, ok := d.tags.take(2); ok {
		t.Fatal("old receipt survived capture loss")
	}
	reopened := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{syntheticDesktop: syntheticDesktop{w: 2, h: 2}, fresh: true},
		stats: captureStats{cursorInVideo: true}}
	d.open = func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return reopened, nil }
	if err := d.prepare(d.retry); err != nil {
		t.Fatal(err)
	}
	tickDesktopSurface(t, d, d.retry, raw, true)
	if d.cap != reopened || !d.ready || !d.waitIDR || !d.forceIDR ||
		!slices.Equal(owners, []input.CursorOwner{input.CursorSeparate, input.CursorInVideo}) {
		t.Fatal("missing fresh DXGI cursor and IDR transition", owners)
	}
}

func TestDesktopDXGIStallReopenRateLimit(t *testing.T) {
	for _, path := range []CapturePath{CaptureDXGIVP, CaptureDXGICPU, CaptureGDIDIB} {
		t.Run(path.String(), func(t *testing.T) { testDesktopStallReopen(t, path) })
	}
}

func testDesktopStallReopen(t *testing.T, path CapturePath) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}, stats: captureStats{path: path}}
	if path == CaptureGDIDIB {
		c.stats.dibReason = "initial-frame-timeout"
	}
	var activity time.Time
	d := c.source(SourceControl{Mode: ViewerControlSim, InputActivity: func() time.Time { return activity },
		HostControlsAvailable: func() bool { return true }})
	defer d.close()
	d.open = func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return c, nil }
	d.stall.dxgiTimeout = 3 * time.Second
	raw := make([]byte, FrameBytes(2, 2))
	now := time.Now()
	tickDesktopSurface(t, d, now, raw, true)
	d.accepted(now, 1, raw)
	// A single DIB fallback frame can be followed by only DXGI timeouts.
	c.fresh, c.stats = false, captureStats{dxgiTimeout: 1}
	idle := now.Add(time.Hour)
	tickDesktopSurface(t, d, idle, raw, true)
	d.accepted(idle, 2, raw)
	if c.closed != 0 || d.path != path || d.stall.lastFresh != now {
		t.Fatal("idle keepalive changed the capture or native freshness")
	}
	activity = idle.Add(time.Second)
	deadline := activity.Add(d.stall.dxgiTimeout)
	tickDesktopSurface(t, d, deadline.Add(-time.Millisecond), raw, true)
	if c.closed != 0 {
		t.Fatal("capture closed before the input deadline")
	}
	tickDesktopSurface(t, d, deadline, raw, true)
	if c.closed != 1 || d.lastPauseReason != "stale capture after input" || d.wgcCursorFailed ||
		d.stall.dxgiRetryAfter != deadline.Add(30*time.Second) {
		t.Fatal("stall did not schedule rate-limited capture recovery")
	}
	if err := d.prepare(d.retry); err != nil {
		t.Fatal(err)
	}
	c.fresh, c.stats = true, captureStats{path: path}
	tickDesktopSurface(t, d, d.retry, raw, true)
	c.fresh = false
	activity = d.retry.Add(time.Second)
	tickDesktopSurface(t, d, activity.Add(time.Second), raw, true)
	tickDesktopSurface(t, d, activity.Add(time.Minute), raw, true)
	if c.closed != 1 || !d.ready {
		t.Fatal("repeated reopen without new input after cooldown")
	}
	activity = activity.Add(2 * time.Minute)
	tickDesktopSurface(t, d, activity.Add(d.stall.dxgiTimeout), raw, true)
	if c.closed != 2 {
		t.Fatal("new input after cooldown did not rearm recovery")
	}
}

func TestDesktopWGCRejectedProbeKeepsDXGI(t *testing.T) {
	for _, rejected := range []string{"open", "size", "geometry"} {
		t.Run(rejected, func(t *testing.T) {
			dxgi := &desktopSurfaceFixture{fixtureCapture: fixtureCapture{fresh: true}}
			wgc := &fixtureCapture{syntheticDesktop: syntheticDesktop{w: 2, h: 2}}
			var owners []input.CursorOwner
			var probes int
			d := dxgi.source(SourceControl{
				Mode: ViewerControlSim,
				Selected: func(_ input.Rect, owner input.CursorOwner) error {
					owners = append(owners, owner)
					return nil
				},
				Suspended: func() { t.Fatal("a rejected probe suspended input") },
			})
			defer d.close()
			d.openWGC = func(bool) (desktopCapture, error) {
				probes++
				switch rejected {
				case "open":
					return nil, errors.New("synthetic WGC open failure")
				case "size":
					wgc.w = 4
				case "geometry":
					wgc.geometryErr = errors.New("unknown geometry")
				}
				return wgc, nil
			}
			now := time.Now()
			raw := make([]byte, FrameBytes(2, 2))
			tickDesktopSurface(t, d, now, raw, true)
			dxgi.stats.cursorInVideo = true
			tickDesktopSurface(t, d, now.Add(time.Millisecond), raw, true)
			if probes != 1 || !d.wgcCursorFailed || d.wgcProbeActive || d.awaitFresh || !d.ready ||
				d.cap != dxgi || dxgi.closed != 0 || d.owner != input.CursorInVideo ||
				!slices.Equal(owners, []input.CursorOwner{input.CursorSeparate, input.CursorInVideo}) {
				t.Fatalf("rejected WGC probe stopped DXGI cursor fallback: probes=%d, owners=%v", probes, owners)
			}
			if rejected != "open" && wgc.closed != 1 {
				t.Fatalf("rejected WGC capture closed %d times", wgc.closed)
			}
		})
	}
}

func TestDesktopWGCProbeRespectsBackendOverride(t *testing.T) {
	for _, backend := range []string{"", "auto", "dxgi", "gdi", "wgc"} {
		t.Run(fmt.Sprintf("backend=%q", backend), func(t *testing.T) {
			t.Setenv("LANDREMOTE_CAPTURE_BACKEND", backend)
			want := backend == "" || backend == "auto"
			if got := nativeDesktopBackend().openWGC != nil; got != want {
				t.Fatalf("WGC probe enabled=%t, want %t", got, want)
			}
		})
	}
}

func TestDirectDesktopContinuity(t *testing.T) {
	for _, why := range []string{"capture loss", "desktop switch", "independent host observation"} {
		for _, revoke := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/revoked=%t", why, revoke), func(t *testing.T) {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				start := time.Now()
				first := &syntheticDesktop{w: 4, h: 2, pixel: 200}
				second := &syntheticDesktop{w: 4, h: 2, pixel: 100}
				var saves, opens, suspends, issues int
				ordinary, revoked, invalid := true, false, false
				d := desktopSource{width: 4, height: 2, log: func(string) {},
					desktopBackend: desktopBackend{
						observeDesktop: ordinaryClassifier(&ordinary),
						open: func(bind bool, kind hostaccess.Desktop, _ bool) (desktopCapture, error) {
							if !bind || kind != hostaccess.UserDesktop {
								t.Fatalf("headless capture bind=%t kind=%v", bind, kind)
							}
							opens++
							if opens == 1 {
								return first, nil
							}
							return second, nil
						},
					},
					ctl: SourceControl{
						Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
						Revoked: func() bool { return revoked }, NeedsSelection: func() bool { return invalid },
						Selected: func(r input.Rect, o input.CursorOwner) error {
							saves++
							invalid = false
							if r.Width != 4 || o != input.CursorSeparate {
								t.Fatal("wrong selection")
							}
							return nil
						},
						Suspended: func() {
							if first.closed != 1 {
								t.Fatal("suspended before releasing native capture")
							}
							suspends++
						},
						Issue: func() (FrameTag, bool) { issues++; return FrameTag{Epoch: uint64(saves), Serial: uint64(issues)}, true },
					},
				}
				defer d.close()
				raw := make([]byte, FrameBytes(4, 2))
				tick := func(after time.Duration, want bool) {
					t.Helper()
					now := start.Add(after)
					if e := d.prepare(now); e != nil {
						t.Fatal(e)
					}
					due, e := d.next(now, raw, false)
					if e != nil || due != want {
						t.Fatalf("t=%v due=%t err=%v", after, due, e)
					}
					if due {
						d.accepted(now, after.Nanoseconds()/100, raw)
					}
				}
				key := []byte{0, 0, 1, 0x65}
				tick(0, true)
				if tag, ok := d.output(0, key); !ok || tag.Epoch != 1 || !first.excluded {
					t.Fatal("missing initial frame authority")
				}
				// Leave another sample in the encoder before the authority changes.
				d.accepted(start, 1, raw)
				switch why {
				case "capture loss":
					first.loss = true
				case "desktop switch":
					ordinary = false
				case "independent host observation":
					invalid = true
				}
				tick(time.Millisecond, true)
				if first.closed != 1 || suspends != 1 || !d.paused || issues != 2 {
					t.Fatal("capture failed to suspend")
				}
				if !bytes.Equal(raw[:8], bytes.Repeat([]byte{24}, 8)) || !bytes.Equal(raw[8:], bytes.Repeat([]byte{128}, 4)) {
					t.Fatal("placeholder retained desktop pixels")
				}
				if _, ok := d.output(1, key); ok {
					t.Fatal("prior encoder AU survived capture loss")
				}
				revoked = revoke
				tick(100*time.Millisecond, false)
				ordinary = false
				tick(500*time.Millisecond, false)
				tick(1100*time.Millisecond, true)
				if issues != 2 || saves != 1 || opens != 1 || suspends != 1 {
					t.Fatal("placeholder touched input")
				}
				ordinary = true
				tick(1500*time.Millisecond, true)
				if opens != 2 || !d.ready || second.excluded == revoke || raw[0] != 100 {
					t.Fatal("capture did not recover")
				}
				if _, ok := d.output((1100*time.Millisecond).Nanoseconds()/100, key); !d.forceIDR || ok {
					t.Fatal("old placeholder survived recovery")
				}
				ts := (1500 * time.Millisecond).Nanoseconds() / 100
				d.tags.put(ts-1, FrameTag{})
				if _, ok := d.output(ts-1, []byte{0, 0, 1, 0x41}); ok {
					t.Fatal("recovery started on a predicted frame")
				}
				tag, ok := d.output(ts, key)
				if !ok {
					t.Fatal("recovering IDR missing")
				}
				if revoke {
					if tag.Epoch != 0 || issues != 2 || saves != 1 {
						t.Fatal("revoked session rearmed")
					}
				} else if tag.Epoch != 2 || saves != 2 {
					t.Fatal("fresh authority missing")
				}
			})
		}
	}
}

func TestDirectDesktopContinuityObservationDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		captured, live                  hostaccess.Desktop
		fixed, revoked, readOnly, allow bool
		want                            string
	}{
		{"unavailable", hostaccess.Unknown, hostaccess.Unknown, false, false, false, true, "desktop unavailable (open_input_desktop_err=5)"},
		{"lost observation", hostaccess.UserDesktop, hostaccess.Unknown, false, false, false, true, "desktop changed (user-desktop -> unknown: open_input_desktop_err=5)"},
		{"desktop switch", hostaccess.UserDesktop, hostaccess.LoginScreen, false, false, false, true, "desktop changed (user-desktop -> login-screen)"},
		{"unlock", hostaccess.LoginScreen, hostaccess.UserDesktop, false, false, false, true, "desktop changed (login-screen -> user-desktop)"},
		{"picker", hostaccess.UserDesktop, hostaccess.LoginScreen, true, false, false, true, "login desktop ineligible: fixed-selection"},
		{"revoked", hostaccess.LoginScreen, hostaccess.LoginScreen, false, true, false, true, "login desktop ineligible: revoked"},
		{"read only", hostaccess.Unknown, hostaccess.LoginScreen, false, false, true, true, "login desktop ineligible: read-only"},
		{"policy opt-out", hostaccess.Unknown, hostaccess.LoginScreen, false, false, false, false, "login desktop ineligible: policy-denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged string
			d := desktopSource{
				desktopBackend: desktopBackend{
					observeDesktop: func() (hostaccess.Desktop, string) { return tc.live, "open_input_desktop_err=5" },
					allowLogin:     func() bool { return tc.allow },
				},
				capturedDesktop: tc.captured, fixedSelection: tc.fixed, revoked: tc.revoked,
				ctl: SourceControl{Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true }},
				log: func(msg string) { logged = msg },
			}
			if tc.readOnly {
				d.ctl.Mode = ViewerReadOnly
			}
			if tc.captured != hostaccess.Unknown {
				d.cap = &syntheticDesktop{}
			}
			if err := d.prepare(time.Now()); err != nil {
				t.Fatal(err)
			}
			if want := "capture paused (" + tc.want + "); retrying"; logged != want || !d.paused || d.cap != nil {
				t.Fatalf("log=%q, want %q, paused=%v, capture=%v", logged, want, d.paused, d.cap)
			}
		})
	}
}

func TestDirectDesktopContinuityLoginPolicy(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			kind := hostaccess.UserDesktop
			var selected, suspended, issues int
			var selectedKinds, openedKinds []hostaccess.Desktop
			c := &fixtureCapture{fresh: true}
			d := c.source(SourceControl{Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
				SelectedDesktop: func(k hostaccess.Desktop, _ input.Rect, _ input.CursorOwner) error {
					selected++
					selectedKinds = append(selectedKinds, k)
					return nil
				},
				Suspended: func() { suspended++ }, Issue: func() (FrameTag, bool) { issues++; return FrameTag{Serial: uint64(issues)}, true },
			})
			defer d.close()
			d.observeDesktop = func() (hostaccess.Desktop, string) { return kind, "synthetic" }
			d.allowLogin = func() bool { return allow }
			d.open = func(_ bool, k hostaccess.Desktop, _ bool) (desktopCapture, error) {
				openedKinds = append(openedKinds, k)
				return c, nil
			}
			raw := make([]byte, FrameBytes(2, 2))
			now := time.Now()
			var serial int64
			tick := func(wantReady bool) {
				t.Helper()
				now = now.Add(2 * time.Second)
				serial++
				if err := d.prepare(now); err != nil {
					t.Fatal(err)
				}
				due, err := d.next(now, raw, true)
				if err != nil || !due || d.ready != wantReady {
					t.Fatalf("desktop %v ready %v due %v err %v", kind, d.ready, due, err)
				}
				d.accepted(now, serial, raw)
				if !wantReady && (!d.paused || raw[0] != 24) {
					t.Fatal("retained pixels while paused")
				}
			}
			tick(true)
			kind = hostaccess.LoginScreen
			tick(false)
			if _, ok := d.output(1, []byte{0, 0, 1, 0x65}); ok {
				t.Fatal("old ordinary packet survived transition")
			}
			tick(allow)
			if allow && (selected != 2 || issues != 2 || d.capturedDesktop != hostaccess.LoginScreen) {
				t.Fatal("missing fresh login selection")
			}
			kind = hostaccess.UserDesktop
			if allow {
				tick(false)
			}
			tick(true)
			kind = hostaccess.Unknown
			tick(false)
			tick(false)
			want := 2
			wantKinds := []hostaccess.Desktop{hostaccess.UserDesktop, hostaccess.UserDesktop}
			wantOpens := []hostaccess.Desktop{hostaccess.UserDesktop}
			if allow {
				want = 3
				wantKinds = []hostaccess.Desktop{hostaccess.UserDesktop, hostaccess.LoginScreen, hostaccess.UserDesktop}
				wantOpens = []hostaccess.Desktop{hostaccess.LoginScreen, hostaccess.UserDesktop}
			}
			if issues != want || selected != want || suspended != want {
				t.Fatalf("issues %d selected %d suspended %d", issues, selected, suspended)
			}
			if len(selectedKinds) != len(wantKinds) || len(openedKinds) != len(wantOpens) {
				t.Fatalf("selectedKinds=%v openedKinds=%v", selectedKinds, openedKinds)
			}
			for i := range wantKinds {
				if selectedKinds[i] != wantKinds[i] {
					t.Fatalf("selectedKinds[%d]=%v want=%v", i, selectedKinds[i], wantKinds[i])
				}
			}
			for i := range wantOpens {
				if openedKinds[i] != wantOpens[i] {
					t.Fatalf("openedKinds[%d]=%v want=%v", i, openedKinds[i], wantOpens[i])
				}
			}
		})
	}
	t.Run("ordinary-only Selected callback refuses LoginScreen", func(t *testing.T) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		kind := hostaccess.LoginScreen
		var selected int
		c := &fixtureCapture{fresh: true}
		d := c.source(SourceControl{
			Mode:                  ViewerControlSim,
			HostControlsAvailable: func() bool { return true },
			Selected:              func(input.Rect, input.CursorOwner) error { selected++; return nil },
		})
		defer d.close()
		d.cap = nil
		d.capturedDesktop = hostaccess.Unknown
		d.observeDesktop = func() (hostaccess.Desktop, string) { return kind, "synthetic" }
		d.allowLogin = func() bool { return true }
		raw := make([]byte, FrameBytes(2, 2))
		now := time.Now()
		if err := d.prepare(now); err != nil {
			t.Fatal(err)
		}
		if due, err := d.next(now, raw, true); err != nil || !due || d.ready || selected != 0 || raw[0] != 24 {
			t.Fatalf("ordinary-only Selected accepted LoginScreen: due=%t err=%v ready=%t selected=%d", due, err, d.ready, selected)
		}
	})
}

func TestReadOnlySwitchDuringGrab(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	now := time.Now()
	ordinary, gui := true, true
	var suspends int
	c := &syntheticDesktop{w: 4, h: 2, pixel: 245, onGrab: func() { ordinary = false }}
	d := desktopSource{width: 4, height: 2, log: func(string) {},
		desktopBackend: desktopBackend{open: func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return c, nil }, observeDesktop: ordinaryClassifier(&ordinary)},
		ctl:            SourceControl{HostControlsAvailable: func() bool { return gui }, Suspended: func() { suspends++ }},
	}
	defer d.close()
	if e := d.prepare(now); e != nil {
		t.Fatal(e)
	}
	raw := make([]byte, FrameBytes(4, 2))
	due, e := d.next(now, raw, false)
	if e != nil || !due || d.ready || bytes.Contains(raw, []byte{245}) || suspends != 1 || c.closed != 1 {
		t.Fatal("read-only switch exposed stale capture", e)
	}
	gui = false
	if err := d.prepare(now.Add(time.Millisecond)); !errors.Is(err, ErrWindowClosed) {
		t.Fatal("continued after local management went away", err)
	}
}

func TestDirectDesktopContinuitySwitchBeforeReceipt(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	kind := hostaccess.UserDesktop
	c := &fixtureCapture{fresh: true}
	d := c.source(SourceControl{Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
		Issue: func() (FrameTag, bool) { t.Fatal("issued a receipt after desktop switch"); return FrameTag{}, false }})
	defer d.close()
	d.observeDesktop = func() (hostaccess.Desktop, string) { return kind, "synthetic" }
	d.allowLogin = func() bool { return true }
	now := time.Now()
	raw := make([]byte, FrameBytes(2, 2))
	if err := d.prepare(now); err != nil {
		t.Fatal(err)
	}
	if due, err := d.next(now, raw, true); err != nil || !due {
		t.Fatalf("due=%t err=%v", due, err)
	}
	kind = hostaccess.LoginScreen
	d.accepted(now, 7, raw)
	if _, ok := d.output(7, []byte{0, 0, 1, 0x65}); ok || !d.paused || c.closed != 1 {
		t.Fatal("retained stale encoder sample")
	}
}

func TestQueuedCaptureDroppedOnDesktopSwitch(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ordinary := true
	c := new(fixtureCapture)
	c.fresh = true
	s := c.source(SourceControl{HostControlsAvailable: func() bool { return true }})
	s.observeDesktop = ordinaryClassifier(&ordinary)
	now := time.Now()
	if err := s.prepare(now); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, FrameBytes(2, 2))
	if due, err := s.next(now, raw, true); err != nil || !due {
		t.Fatal("failed to capture", err)
	}
	s.accepted(now, 1, raw)
	ordinary = false
	if _, ok := s.output(1, []byte{0, 0, 1, 0x65}); ok || !s.paused || c.closed != 1 {
		t.Fatal("encoder delivered a picture after lock")
	}
}

func TestPickerRetainsConsentAcrossLock(t *testing.T) {
	for _, mode := range []ViewerMode{ViewerReadOnly, ViewerControlSim} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			ordinary := true
			saves, suspensions, restarts := 0, 0, 0
			// The same capture represents the one item returned by the picker;
			// the recovery opener can only restart that retained item.
			item := new(fixtureCapture)
			item.fresh = true
			s := item.source(SourceControl{
				Mode: mode, HostControlsAvailable: func() bool { return true },
				Selected:  func(input.Rect, input.CursorOwner) error { saves++; return nil },
				Suspended: func() { suspensions++ },
			})
			s.observeDesktop = ordinaryClassifier(&ordinary)
			s.fixedSelection = true
			s.open = func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { restarts++; return item, nil }
			raw := make([]byte, FrameBytes(2, 2))
			start := time.Now()
			next := func(offset time.Duration) {
				t.Helper()
				now := start.Add(offset)
				if err := s.prepare(now); err != nil {
					t.Fatal(err)
				}
				due, err := s.next(now, raw, false)
				if err != nil || !due {
					t.Fatalf("due=%t err=%v", due, err)
				}
				s.accepted(now, offset.Nanoseconds()/100, raw)
			}
			next(0)
			ordinary = false
			next(time.Millisecond)
			if raw[0] != 24 || item.closed != 1 || suspensions != 1 {
				t.Fatal("picker failed to blank/stop WGC pool")
			}
			ordinary = true
			next(time.Second)
			wantSaves := 0
			if mode != ViewerReadOnly {
				wantSaves = 2
			}
			if restarts != 1 || item.grabs != 2 || raw[0] != 42 || saves != wantSaves {
				t.Fatalf("picker restarts=%d grabs=%d selections=%d", restarts, item.grabs, saves)
			}
			ordinary = false
			next(2 * time.Second)
			ordinary = true
			item.w = 4
			if err := s.prepare(start.Add(3 * time.Second)); !errors.Is(err, ErrSelectionRequired) {
				t.Fatalf("picker silently changed target size: %v", err)
			}
			s.close()
		})
	}
}

func TestPickerItemClosedWhileLocked(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ordinary, closed := true, false
	item := &fixtureCapture{fresh: true}
	s := item.source(SourceControl{HostControlsAvailable: func() bool { return true }})
	defer s.close()
	s.fixedSelection = true
	s.observeDesktop = ordinaryClassifier(&ordinary)
	s.selectionClosed = func() bool { return closed }
	s.open = func(bool, hostaccess.Desktop, bool) (desktopCapture, error) {
		t.Fatal("reopened picker capture after lock")
		return nil, ErrSelectionRequired
	}
	now := time.Now()
	if err := s.prepare(now); err != nil {
		t.Fatal(err)
	}
	if due, err := s.next(now, make([]byte, FrameBytes(2, 2)), false); err != nil || !due {
		t.Fatalf("first picker frame due=%t err=%v", due, err)
	}
	ordinary = false
	if err := s.prepare(now.Add(time.Millisecond)); err != nil || !s.paused || item.closed != 1 {
		t.Fatalf("picker suspension paused=%t closes=%d err=%v", s.paused, item.closed, err)
	}
	closed = true
	if err := s.prepare(now.Add(2 * time.Millisecond)); !errors.Is(err, ErrSelectionRequired) {
		t.Fatalf("closure during retry backoff: %v", err)
	}
}

func TestPickerChallengeInterruptedByLock(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var ordinary, seen bool
	ordinary = true
	var selections, probes int
	c := new(fixtureCapture)
	c.fresh = true
	d := c.source(SourceControl{
		Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
		Selected: func(input.Rect, input.CursorOwner) error { selections++; return nil },
	})
	d.fixedSelection = true
	d.observeDesktop = ordinaryClassifier(&ordinary)
	d.verifySelection = func(raw []byte) (bool, error) {
		probes++
		if raw[0] != 42 {
			t.Fatal("challenge evaluated stale pixels")
		}
		return seen, nil
	}
	start := time.Now()
	raw := make([]byte, FrameBytes(2, 2))
	tick := func(after time.Duration, want byte) {
		t.Helper()
		now := start.Add(after)
		if err := d.prepare(now); err != nil {
			t.Fatal(err)
		}
		due, err := d.next(now, raw, true)
		if err != nil || !due || raw[0] != want {
			t.Fatalf("t=%v due=%t marker/blank=%d want=%d err=%v", after, due, raw[0], want, err)
		}
		d.accepted(now, after.Nanoseconds()/100, raw)
	}
	tick(0, 24)
	ordinary = false
	tick(time.Second, 24)
	tick(20*time.Second, 24) // the challenge must not time out on an unavailable desktop
	ordinary, seen = true, true
	tick(21*time.Second, 24)
	if selections != 0 || probes != 2 || c.closed != 1 {
		t.Fatal("granted before challenge and a following capture")
	}
	tick(22*time.Second, 42)
	if selections != 1 || probes != 2 {
		t.Fatal("verified WGC item did not recover")
	}
	d.close()
}

// One real H.264 MFT source and one decoder span the switch. Only synthetic
// capture, loss and clocked retry take the place of a physical host.
func TestDesktopPipelineRebuild(t *testing.T) {
	for _, width := range []int{320, 640} {
		t.Run(fmt.Sprintf("recover-%d", width), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			first := &syntheticDesktop{w: 320, h: 240, pixel: 90}
			second := &syntheticDesktop{w: width, h: 240, pixel: 160}
			var opens, selected, suspended, placeholders, encoders, issues, recovered int
			var allowReopen bool
			var samples []Sample
			done := errors.New("fixture complete")
			ctl := SourceControl{
				Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true },
				Suspended: func() { suspended++ },
				Selected: func(r input.Rect, o input.CursorOwner) error {
					selected++
					want := 320
					if selected == 2 {
						want = width
					}
					if int(r.Width) != want || o != input.CursorSeparate {
						return errors.New("unexpected selection")
					}
					return nil
				},
				Issue: func() (FrameTag, bool) {
					issues++
					return FrameTag{Epoch: uint64(selected), Serial: uint64(issues), Proof: [16]byte{1}}, true
				},
				Bitrate: func() uint32 { return 4 * Mbps },
			}
			backend := desktopBackend{observeDesktop: func() (hostaccess.Desktop, string) { return hostaccess.UserDesktop, "" }, open: func(bool, hostaccess.Desktop, bool) (desktopCapture, error) {
				opens++
				if opens == 1 {
					return first, nil
				}
				if !allowReopen {
					return nil, ErrCaptureLost
				}
				return second, nil
			}}
			var firstBlank uint32
			var blankIssues int
			err := runSourceWithBackend(ctx, "desktop", new(atomic.Bool), func(s Sample) error {
				samples = append(samples, s)
				_, tag, tagged, err := ExtractFrameTag(s.Data)
				if err != nil {
					return err
				}
				switch {
				case suspended == 0:
					if !tagged || tag.Epoch != 1 {
						return errors.New("initial capture missing tag")
					}
					first.loss = true
				case selected == 1:
					if tagged {
						return errors.New("placeholder tagged")
					}
					if placeholders == 0 {
						if !Keyframe(s.Data) {
							return errors.New("first blank was not IDR")
						}
						firstBlank = s.Stamp
						blankIssues = issues
					} else {
						if s.Stamp-firstBlank > 3*90000 {
							return errors.New("placeholder keepalive gap")
						}
						if issues != blankIssues {
							return errors.New("placeholder issued input")
						}
						allowReopen = s.Stamp-firstBlank >= 90000
					}
					placeholders++
				case selected == 2:
					if !tagged || tag.Epoch != 2 || (recovered == 0 && !Keyframe(s.Data)) {
						return errors.New("recovery missing fresh tag/IDR")
					}
					recovered++
					if recovered >= 6 {
						return done
					}
				}
				return nil
			}, func(s string) {
				if strings.HasPrefix(s, "encoder:") {
					encoders++
					if !strings.Contains(s, " [h264 4:2:0] (") {
						t.Errorf("missing active codec and chroma: %s", s)
					}
					if !strings.Contains(s, "4.0 Mbps") {
						t.Errorf("bitrate preference lost: %s", s)
					}
				}
			}, ctl, Pattern, backend)
			wantEncoders := 1
			if width != 320 {
				wantEncoders++
			}
			if !errors.Is(err, done) || first.closed != 1 || second.closed != 1 || suspended != 1 || placeholders < 2 || encoders != wantEncoders {
				t.Fatalf("err=%v closed=%d/%d suspensions=%d blanks=%d encoders=%d", err, first.closed, second.closed, suspended, placeholders, encoders)
			}
			queue := make(chan Sample, len(samples))
			for _, s := range samples {
				queue <- s
			}
			var blank bool
			err = SinkWithControl(ctx, false, queue, SinkControl{Mode: ViewerControlSim, Frame: func(raw []byte, _ bool, tag FrameTag, tagged bool) error {
				if !tagged {
					// A decoder can produce an extra uncredited picture when the
					// IDR restarts its timing. Wait for a matching receipt.
					if blank && len(raw) == FrameBytes(width, 240) && raw[0] >= 156 && raw[0] <= 164 {
						return nil
					}
					for i, p := range raw {
						want := 24
						if i >= 320*240 {
							want = 128
						}
						if int(p) < want-4 || int(p) > want+4 {
							return fmt.Errorf("decoded synthetic blank byte %d = %d, want %d (size %d)", i, p, want, len(raw))
						}
					}
					blank = true
				}
				if tagged && tag.Epoch == 2 {
					if !blank || len(raw) != FrameBytes(width, 240) {
						return errors.New("decoder retained old size or missed blank")
					}
					return done
				}
				return nil
			}}, func(string) {})
			if !errors.Is(err, done) {
				t.Fatal("same decoder recovery", err)
			}
		})
	}
}

func TestDirectDesktopContinuityPauseDiagnostics(t *testing.T) {
	start := time.Now()
	var logs []string
	var suspends int
	d := desktopSource{
		log: func(msg string) { logs = append(logs, msg) },
		ctl: SourceControl{Suspended: func() { suspends++ }},
	}
	// A placeholder can pause the source before the first explicit loss.
	d.pause()
	d.lostReason(start, "first failure")
	d.lostReason(start.Add(time.Second), "first failure")
	d.lostReason(start.Add(time.Second), "changed failure")
	d.lostReason(start.Add(3999*time.Millisecond), "changed failure")
	d.lostReason(start.Add(4*time.Second), "changed failure")
	d.paused = false
	d.lostReason(start.Add(4100*time.Millisecond), "changed failure")

	want := []string{
		"capture paused (first failure); retrying",
		"capture paused (changed failure); retrying",
		"capture paused (changed failure); retrying",
		"capture paused (changed failure); retrying",
	}
	if !slices.Equal(logs, want) || suspends != 2 {
		t.Fatalf("logs = %v, suspends = %d", logs, suspends)
	}
}

func TestDirectDesktopContinuityLoginDXGIRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts []bool
	}{
		{"bounded retries", &preferredDXGIOpenError{cause: ErrCaptureLost}, []bool{true, true, true, true, true, false}},
		{"unsupported", &preferredDXGIOpenError{unsupported: true, cause: ErrCaptureLost}, []bool{true, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			c := &fixtureCapture{}
			d := c.source(SourceControl{Mode: ViewerControlSim, HostControlsAvailable: func() bool { return true }})
			d.close()
			defer d.close()
			kind := hostaccess.LoginScreen
			d.observeDesktop = func() (hostaccess.Desktop, string) { return kind, "synthetic" }
			d.allowLogin = func() bool { return true }
			var attempts []bool
			var logs []string
			d.log = func(msg string) { logs = append(logs, msg) }
			d.open = func(_ bool, opened hostaccess.Desktop, preferDXGI bool) (desktopCapture, error) {
				if opened != hostaccess.LoginScreen {
					t.Fatalf("open on desktop %v", opened)
				}
				attempts = append(attempts, preferDXGI)
				if len(attempts) == 1 {
					// A desktop attachment failure never reaches DXGI.
					return nil, ErrCaptureLost
				}
				if preferDXGI {
					return nil, tc.err
				}
				return c, nil
			}
			now := time.Now()
			for range tc.attempts {
				if err := d.prepare(now); err != nil {
					t.Fatal(err)
				}
				now = now.Add(350 * time.Millisecond)
			}
			if !slices.Equal(attempts, tc.attempts) || d.cap != c || d.loginOpenFailures != 4 {
				t.Fatalf("attempts = %v, capture open = %t, failures = %d", attempts, d.cap == c, d.loginOpenFailures)
			}
			raw := make([]byte, FrameBytes(2, 2))
			if _, err := d.next(d.opened.Add(3*time.Second), raw, true); err != nil || d.cap == nil || d.ready || d.loginOpenFailures != 4 {
				t.Fatalf("initial grace: open = %t, ready = %t, failures = %d, error = %v", d.cap != nil, d.ready, d.loginOpenFailures, err)
			}
			c.fresh = true
			for range 2 {
				if _, err := d.next(d.opened.Add(3200*time.Millisecond), raw, true); err != nil {
					t.Fatal(err)
				}
			}
			if !d.ready || d.loginOpenFailures != 0 {
				t.Fatalf("after first frame: ready = %t, failures = %d", d.ready, d.loginOpenFailures)
			}
			openLog := "capture [login-screen]: synthetic (2x2)"
			frameLog := "capture [login-screen]: first frame ready"
			if count := strings.Count(strings.Join(logs, "\n"), frameLog); !slices.Contains(logs, openLog) || count != 1 {
				t.Fatalf("unexpected capture logs: %v", logs)
			}
			d.lostReason(now, "capture lost")
			previousAttempts := len(attempts)
			if err := d.prepare(d.retry); err != nil {
				t.Fatal(err)
			}
			if len(attempts) <= previousAttempts || !attempts[previousAttempts] || d.loginOpenFailures == 0 {
				t.Fatalf("did not restart DXGI preference after delivery: %v", attempts)
			}
			kind = hostaccess.Unknown
			if err := d.prepare(d.retry.Add(-time.Millisecond)); err != nil || d.loginOpenFailures != 0 {
				t.Fatalf("desktop change: failures = %d, error = %v", d.loginOpenFailures, err)
			}
		})
	}
}
