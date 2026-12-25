//go:build windows && cgo

package winmedia

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

func TestSourceWindowPolicy(t *testing.T) {
	unexpected := func() bool { t.Fatal("non-desktop source probed host GUI"); return false }
	for _, tc := range []struct {
		name, mode string
		available  func() bool
		want       bool
	}{
		{"standalone", "desktop", nil, true},
		{"GUI unavailable", "desktop", func() bool { return false }, true},
		{"GUI available", "desktop", func() bool { return true }, false},
		{"picker owns selection and pixel challenge", "picker", unexpected, true},
		{"synthetic", "pattern", unexpected, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := sourceNeedsWindow(tc.mode, SourceControl{HostControlsAvailable: tc.available}); err != nil || got != tc.want {
				t.Fatalf("needs window = %t, %v, want %t", got, err, tc.want)
			}
		})
	}
	for _, available := range []bool{true, false} {
		ctl := SourceControl{HeadlessDesktop: true, HostControlsAvailable: func() bool { return available }}
		needWindow, err := sourceNeedsWindow("desktop", ctl)
		if needWindow || available && err != nil || !available && !errors.Is(err, ErrWindowClosed) {
			t.Fatalf("daemon available=%t: window=%t err=%v", available, needWindow, err)
		}
	}
}

// No HWND, monitor, WGC, or encoder. Only the test thread's queue is pumped.
type fixtureCapture struct {
	syntheticDesktop
	fresh                         bool
	grabs, checks, cursorRestores int
	geometryErr, cursorErr        error
}

func (c *fixtureCapture) grab(raw []byte, _, _ int) (bool, error) {
	c.grabs++
	if c.fresh {
		raw[0] = 42
	}
	return c.fresh, nil
}
func (c *fixtureCapture) geometry() (input.Rect, bool) {
	c.checks++
	return input.Rect{Width: 2, Height: 2}, c.geometryErr == nil
}
func (c *fixtureCapture) includeCursor() error { c.cursorRestores++; return c.cursorErr }
func (c *fixtureCapture) source(ctl SourceControl) *desktopSource {
	c.w, c.h = 2, 2
	return &desktopSource{
		desktopBackend: desktopBackend{observeDesktop: func() (hostaccess.Desktop, string) { return hostaccess.UserDesktop, "" }, open: func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return c, nil }},
		ctl:            ctl, cap: c, capturedDesktop: hostaccess.UserDesktop, width: 2, height: 2, opened: time.Now(), log: func(string) {},
	}
}

func TestDrainWakePendingCapture(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c := &fixtureCapture{fresh: true}
	d := c.source(SourceControl{Mode: ViewerReadOnly, HostControlsAvailable: func() bool { return true }})
	now := time.Now()
	if err := d.prepare(now); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, FrameBytes(2, 2))
	deliver := func(at time.Time) {
		t.Helper()
		due, err := d.next(at, raw, false)
		if !due || err != nil {
			t.Fatal(due, err)
		}
	}
	deliver(now)
	d.recordSubmission(now, raw, false, false)
	original := raw[0]
	raw[0]++
	credit := false
	retry := func() *pendingCapture {
		t.Helper()
		p, err := d.pendingOnDrain(now.Add(4*time.Millisecond), 2, 2, func() bool { return credit })
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if retry() != nil {
		t.Fatal("retried without credit")
	}
	credit = true
	p := retry()
	if p == nil || p.pixels[0] != original || p.at != now {
		t.Fatal("lost capture pixels or timestamp", p)
	}
	// A newer delivery replaces the rejected sample even if it arrives before credit.
	now = now.Add(8 * time.Millisecond)
	raw[1] = 17
	deliver(now)
	if retry() != nil {
		t.Fatal("superseded capture survived")
	}
	d.recordSubmission(now, raw, true, false)
	p = retry()
	if p == nil || p.pixels[1] != 17 || !p.key || p.at != now {
		t.Fatal(p)
	}
	d.recordSubmission(p.at, p.pixels, p.key, true)
	d.accepted(now, 1, p.pixels)
	if retry() != nil {
		t.Fatal("accepted capture retried twice")
	}
	deliver(now)
	d.recordSubmission(now, raw, false, false)
	if retry() != nil {
		t.Fatal("trailing frame queued for drain")
	}
	d.recordSubmission(now, raw, false, true)
	if d.stats.changed != 2 || d.stats.equal != 1 || d.stats.changedInputs != (inputCounts{3, 1, 2}) || d.stats.repeatInputs != (inputCounts{2, 1, 1}) {
		t.Fatal(d.stats)
	}
	raw[1]++
	deliver(now)
	d.recordSubmission(now, raw, false, false)
	d.observeDesktop = func() (hostaccess.Desktop, string) { return hostaccess.Unknown, "test suspension" }
	if retry() != nil || d.ready || len(d.pacer.pending.pixels) != 0 {
		t.Fatal("pending pixels survived suspension")
	}
}

type captureWithStats struct {
	*fixtureCapture
	stats captureStats
}

func (c *captureWithStats) takeStats() captureStats { return c.stats }

func TestDIBFallbackTransitionStats(t *testing.T) {
	c := &captureWithStats{fixtureCapture: &fixtureCapture{fresh: true}}
	d := c.source(SourceControl{Mode: ViewerReadOnly})
	d.cap = c
	var logs []string
	d.log = func(s string) {
		if strings.HasPrefix(s, "capture fallback:") {
			logs = append(logs, s)
		}
	}
	now := time.Now()
	raw := make([]byte, FrameBytes(2, 2))
	for i, path := range []CapturePath{CaptureDXGIVP, CaptureGDIDIB, CaptureGDIDIB, CaptureDXGIVP, CaptureGDIDIB, CaptureDXGIVP, CaptureGDIDIB} {
		c.stats = captureStats{path: path, grabs: 1}
		c.stats.frames[path] = 1
		if path == CaptureDXGIVP {
			c.stats.dxgiAccum = 3
		} else {
			c.stats.dxgiTimeout = 1
			c.stats.dibReason = "initial-frame-timeout"
			c.stats.cursorInfoOK = true
			c.stats.cursorFlags = 1
		}
		if _, err := d.next(now.Add(time.Duration(i)*time.Second), raw, false); err != nil {
			t.Fatal(err)
		}
	}
	if d.stats.grabs != 7 || d.stats.dxgiAccum != 9 || d.stats.dxgiTimeout != 4 || d.stats.frames[CaptureGDIDIB] != 4 {
		t.Fatal(d.stats)
	}
	if len(logs) != 2 || logs[0] != logs[1] || !strings.Contains(logs[0], "reason=initial-frame-timeout pointerVisible=false lastMouseUpdate=false cursorInfoOK=true cursorFlags=0x1") {
		t.Fatal(logs)
	}
}

func TestManagedDesktopFrames(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode ViewerMode
	}{{"read-only", ViewerReadOnly}, {"control", ViewerControlSim}} {
		t.Run(tc.name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			cap := new(fixtureCapture)
			available, revoked := true, false
			ctl := SourceControl{Mode: tc.mode, HostControlsAvailable: func() bool { return available }}
			if tc.mode != ViewerReadOnly {
				ctl.Revoked = func() bool { return revoked }
			}
			s := cap.source(ctl) // nil standalone window, no pattern generator
			now := time.Now()
			raw := make([]byte, FrameBytes(2, 2))
			tick := func(ms time.Duration, want bool) {
				t.Helper()
				at := now.Add(ms * time.Millisecond)
				if err := s.prepare(at); err != nil {
					t.Fatal(err)
				}
				due, err := s.next(at, raw, false)
				if err != nil || due != want {
					t.Fatalf("at %d ms: due=%t err=%v, want due=%t", ms, due, err, want)
				}
				if due {
					s.accepted(at, int64(ms)*10000, raw)
				}
			}
			tick(0, true) // no pixels yet: neutral placeholder
			cap.fresh = true
			tick(10, true)
			if raw[0] != 42 {
				t.Fatal("capture pixels missing")
			}
			cap.fresh = false
			tick(20, true)
			tick(30, true) // trailing refinement
			tick(40, false)
			tick(250, true) // static keepalive + periodic primary check
			revoked = true
			tick(260, tc.mode != ViewerReadOnly) // no cursor-inclusive delivery yet: blank the cached picture
			cap.fresh = true
			tick(520, true)
			restores := 0
			if tc.mode != ViewerReadOnly {
				restores = 1
			}
			if cap.checks != 3 || cap.cursorRestores != restores || s.revoked != (restores == 1) || cap.grabs != 8 {
				t.Fatalf("capture=%+v revoked=%t", cap, s.revoked)
			}
			available = false
			if err := s.prepare(now.Add(time.Second)); !errors.Is(err, ErrWindowClosed) || cap.grabs != 8 {
				t.Fatalf("lost GUI: err=%v grabs=%d", err, cap.grabs)
			}
		})
	}
}

func TestManagedControlGuardsFailBeforeGrab(t *testing.T) {
	fail := errors.New("fixture failed")
	for _, revoked := range []bool{false, true} {
		cap := &fixtureCapture{geometryErr: fail, cursorErr: fail}
		s := cap.source(SourceControl{
			Mode:                  ViewerControlSim,
			HostControlsAvailable: func() bool { return true },
			Revoked:               func() bool { return revoked },
		})
		err := s.prepare(time.Now())
		if cap.grabs != 0 || (revoked && err != fail) || (!revoked && (err != nil || !s.paused)) {
			t.Fatalf("revoked=%t err=%v capture=%+v", revoked, err, cap)
		}
	}
}

func TestPatternFramesIgnoreHostControls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := errors.New("fixture complete")
	ctl := SourceControl{Mode: ViewerControlSim, HostControlsAvailable: func() bool { t.Fatal("pattern queried GUI"); return false }}
	if err := runSource(ctx, "pattern", new(atomic.Bool), func(Sample) error { return done }, func(string) {}, ctl, Pattern); err != done {
		t.Fatal(err)
	}
}

func TestManagedCapturePumpsOwnThread(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if !pumpMessages(nil) {
		t.Fatal("cannot initialize fixture thread queue")
	}
	// Post WM_QUIT exclusively to this test's locked thread, never a host HWND.
	post := windows.NewLazySystemDLL("user32.dll").NewProc("PostThreadMessageW")
	if ok, _, err := post.Call(uintptr(windows.GetCurrentThreadId()), 0x0012, 0, 0); ok == 0 {
		t.Fatal(err)
	}
	cap := new(fixtureCapture)
	s := cap.source(SourceControl{HostControlsAvailable: func() bool { return true }})
	if err := s.prepare(time.Now()); !errors.Is(err, ErrWindowClosed) || cap.grabs != 0 {
		t.Fatalf("thread quit: err=%v grabs=%d", err, cap.grabs)
	}
}
