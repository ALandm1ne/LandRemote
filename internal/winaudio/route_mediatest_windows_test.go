//go:build windows && cgo && landremote_mediatest

package winaudio

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestHotSwitchABI(t *testing.T) { TestRenderProgressABI(t) }

func TestHotSwitchNativeActivateBudget(t *testing.T) {
	// Only the first activation expires at 60s. The other 179 calls
	// occurred near the end of the first minute, after a slow open.
	at := make([]uint64, 180)
	for i := 1; i < len(at); i++ {
		at[i] = 59999
	}
	at = append(at, 59999, 60000, 60000, 119998, 119999)
	for i, allowed := range testNativeActivations(at) {
		want := i < 180 || i == 181 || i == 184
		if (allowed != 0) != want {
			t.Fatalf("activation %d at %dms: admitted=%d", i, at[i], allowed)
		}
	}
}

func TestHotSwitchNativeCommitRevisionFence(t *testing.T) {
	const (
		converted = 0x3f000000 // 0.5 as IEEE Float32
		silent    = 2          // AUDCLNT_BUFFERFLAGS_SILENT
	)
	for point, tc := range []struct {
		name   string
		status int
		// acquired, released, WASAPI flags, converted first sample, result
		// flags, successful frames, failed stage, old revision authorized.
		want [8]uint32
	}{
		{"authorized", 0, [8]uint32{1, 1, 0, converted, 9, 1, 0, 1}},
		{"before padding", 0, [8]uint32{1, 1, silent, 0, 7, 1, 0, 0}},
		{"inside padding", 0, [8]uint32{1, 1, silent, 0, 7, 1, 0, 0}},
		{"inside GetBuffer", 0, [8]uint32{1, 1, silent, 0, 7, 1, 0, 0}},
		{"after GetBuffer", 0, [8]uint32{1, 1, silent, 0, 7, 1, 0, 0}},
		{"converted before ReleaseBuffer", 0, [8]uint32{1, 1, silent, converted, 7, 1, 0, 0}},
		{"inside ReleaseBuffer", 0, [8]uint32{1, 1, 0, converted, 9, 1, 0, 0}},
		{"failed GetBuffer", 1, [8]uint32{0, 0, 0, 0, 0, 0, 22, 1}},
		{"failed ReleaseBuffer", 3, [8]uint32{1, 1, 0, converted, 0, 0, 23, 1}},
		{"explicit silence", 0, [8]uint32{1, 1, silent, 0, 3, 1, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, got := testNativeWrite(point)
			if status != tc.status || got != tc.want {
				t.Fatalf("status=%d result=%v, want %d %v", status, got, tc.status, tc.want)
			}
		})
	}
}

func TestHotSwitchNativeNotificationCallbacks(t *testing.T) {
	status, s := testNativeNotifications()
	if status != 0 || s.sequence != 7 || s.dirty_mask != 0x7f {
		t.Fatalf("notifications returned %d sequence=%d mask=%#x", status, s.sequence, s.dirty_mask)
	}
	for i, n := range s.counts {
		if (i < 7 && n != 1) || (i == 7 && n != 0) {
			t.Errorf("notification counts %v", s.counts)
		}
	}
}

func TestHotSwitchNativeFormat(t *testing.T) {
	for _, rate := range []int{8000, 16000, 44100, 48000, 96000, 384000} {
		for _, channels := range []int{1, 2, 6, 8} {
			if !testNativeFormat(rate, channels, 1<<channels-1, 32) {
				t.Errorf("rejected %d Hz %d channels", rate, channels)
			}
		}
	}
	for _, tc := range [][4]int{
		{0, 2, 3, 32}, {384001, 2, 3, 32}, {48000, 0, 0, 32}, {48000, 33, math.MaxUint32, 32},
		{48000, 6, 0, 32}, {48000, 6, 0xfc, 32}, {48000, 6, 3, 32}, {48000, 2, 3, 33},
	} {
		if testNativeFormat(tc[0], tc[1], tc[2], tc[3]) {
			t.Errorf("accepted invalid mix %+v", tc)
		}
	}
}

// The physical endpoint gets only silence. Even a broken fence cannot emit
// an audible sample. All driver operations stay on this COM owner.
func TestHotSwitchNativePrimeConsumption(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	control, err := newRenderControl()
	if err != nil {
		t.Fatal(err)
	}
	defer control.destroy()
	control.publish(1, false)
	w, err := control.openWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	id, err := w.resolve("")
	if err != nil {
		if reason := failureReason(err); reason != ReasonTargetMissing && reason != ReasonTargetInactive {
			t.Fatal(OutputDiagnostic(err))
		}
		t.Skipf("no active console endpoint: %s", OutputDiagnostic(err))
	}
	d, err := w.prepare(id)
	if err != nil {
		t.Fatal(OutputDiagnostic(err))
	}
	defer d.close()
	if err := primeCandidate(t.Context(), d, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	p, err := d.probe(true)
	if err != nil || !p.PaddingValid || p.Submitted != uint64(min(d.capacity, max(1, d.rate/100))) || p.consumed() == 0 {
		t.Fatalf("prime failed: %+v %v", p, err)
	}
	control.publish(2, false)
	flags, err := d.write(make([]float32, d.channels), false, 1)
	if err != nil || flags != 7 {
		t.Fatalf("stale native write flags=%d err=%v", flags, err)
	}
	t.Logf("prime consumed %d/%d frames, rate %d, clock frequency %d", p.consumed(), p.Submitted, d.rate, p.ClockFrequency)
}

// A disposable test process bounds the lifetime of a genuinely blocked native
// thread. These delays exercise the real heartbeat and owner teardown without
// changing a device or calling a physical driver.
type delayedControl struct {
	*wasapiControl
	driver mockControl
}

func (c *delayedControl) openWatch() (renderWatch, error) { return &c.driver, nil }
func (c *delayedControl) publish(rev uint64, closing bool) {
	c.wasapiControl.publish(rev, closing)
	c.driver.publish(rev, closing)
}

type lifetimeFault struct {
	name, point string
	stage       uint32
}

func TestHotSwitchNativeLifetime(t *testing.T) {
	const childKey = "LR_AUDIO_MEDIATEST_LIFETIME_CHILD"
	child := os.Getenv(childKey)
	for _, fault := range []lifetimeFault{
		{"SlowReturn", "prepare", 9},
		{"Activate", "prepare", 9},
		{"GetBuffer", "write", 22},
		{"ReleaseBuffer", "release", 23},
		{"Stop", "close", 24},
		{"Release", "close", 26},
		{"Unregister", "unregister", 27},
		{"Enumeration", "", 0},
		{"Diagnostics", "", 0},
	} {
		if child != "" {
			if child == fault.name {
				runLifetimeFault(t, fault)
				return
			}
			continue
		}
		t.Run(fault.name, func(t *testing.T) {
			t.Parallel()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHotSwitchNativeLifetime$", "-test.timeout=10s")
			cmd.Env = append(os.Environ(), childKey+"="+fault.name)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
		})
	}
	if child != "" {
		t.Fatal("unexpected lifetime fault")
	}
}

func runLifetimeFault(t *testing.T, fault lifetimeFault) {
	control, err := newRenderControl()
	if err != nil {
		t.Fatal(err)
	}
	c := &delayedControl{wasapiControl: control.(*wasapiControl)}
	c.driver.open = func(id string) (*renderDevice, error) { return new(mockOutput).device(id, 48000, 2, 960), nil }
	var owner uint32
	c.driver.hook = func(point string) {
		thread := windows.GetCurrentThreadId()
		if owner == 0 {
			owner = thread
		}
		if owner != thread {
			t.Error("driver ownership changed threads")
		}
		if point == fault.point {
			delay := uint32(math.MaxUint32)
			if fault.name == "SlowReturn" {
				delay = 3000
			}
			testNativeDelay(c.wasapiControl, fault.stage, delay)
		}
	}
	a := &PlaybackAuthorization{Revision: 1, Barrier: 1, MediaEpoch: 1, RouteSeq: 1, MediaAllowed: true, SessionAllowed: true, PreferenceVerified: true, Volume: 100}
	events := make(chan RenderEvent, 1)
	opts := RoutedRenderOptions{
		Initial:       RouteIntent{Seq: 1},
		Authorization: func() *PlaybackAuthorization { return a },
		PullFrame:     func([]float32, *PlaybackAuthorization) PulledFrame { return PulledFrame{} },
		Reprime:       func(uint64, uint64) bool { return true },
		OnEvent: func(event RenderEvent) {
			if event.Stage != 0 || fault.name == "Diagnostics" {
				select {
				case events <- event:
				default:
				}
			}
		},
	}
	if fault.name == "Enumeration" {
		testNativeEnumeration(true)
		go func() { _, _ = ListOutputDevices() }()
		deadline := time.Now().Add(2 * time.Second)
		for !testNativeEnumeration(false) {
			if time.Now().After(deadline) {
				t.Fatal("enumeration did not reach synthetic stall")
			}
			time.Sleep(time.Millisecond)
		}
	}
	consumer := make(chan struct{})
	if fault.name == "Diagnostics" {
		go func() {
			<-events
			close(consumer)
			select {} // stopped draining: bounded enqueue must stay independent
		}()
	}
	s, err := startRender(t.Context(), opts, nil, nil, func() (renderControl, error) { return c, nil })
	if err != nil {
		t.Fatal(err)
	}
	if fault.stage == 0 || fault.stage >= 24 {
		waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
		s.stop()
	}
	if fault.stage == 0 {
		if fault.name == "Diagnostics" {
			select {
			case <-consumer:
			case <-time.After(time.Second):
				t.Fatal("no diagnostic delivered")
			}
		}
		select {
		case <-s.Done():
		case <-time.After(time.Second):
			t.Fatal("independent work blocked disposal")
		}
		return
	}
	select {
	case e := <-events:
		if e.Stage != fault.stage {
			t.Fatalf("stage %d, want %d", e.Stage, fault.stage)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing slow-call heartbeat")
	}
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Reason == ReasonBackendUnresponsive })
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if !errors.Is(s.CloseContext(ctx), context.DeadlineExceeded) || isolatedOwner.Load() != s {
		t.Fatal("native stall lost owner or reported premature Done")
	}
	if _, err := OpenRoutedRenderSink(t.Context(), opts); !errors.Is(err, ErrBackendUnresponsive) {
		t.Fatalf("replacement accepted: %v", err)
	}
	select {
	case <-s.Done():
		t.Fatal("Done published before driver returned")
	default:
	}
	if fault.name == "SlowReturn" {
		select {
		case <-s.Done():
			if isolatedOwner.Load() != nil || s.RouteSnapshot().Phase != RouteClosed {
				t.Fatal("slow return left owner quarantined")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("returned call never released owner")
		}
	}
}
