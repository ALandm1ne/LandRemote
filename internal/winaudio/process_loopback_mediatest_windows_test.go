//go:build windows && cgo && !landremote_no_process_loopback && landremote_mediatest

package winaudio

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
	"unsafe"
)

// The fixture is thread-local and owns a nested COM initialization. Pin the
// whole test, including teardown, so no real activation can run in its place.
func installProcessFixture(t *testing.T) *processFixture {
	t.Helper()
	t.Setenv("LR_AUDIO_MEDIATEST", "1")
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	f := testProcessInstall()
	if f == nil {
		t.Fatal("process fixture installation failed")
	}
	t.Cleanup(func() {
		if n := testProcessUninstall(); n != 0 {
			t.Errorf("leaked %d activation handlers or audio clients", n)
		}
	})
	return f
}

func TestProcessActivationLateCompletion(t *testing.T) {
	f := installProcessFixture(t)
	if status, stage, hr := testProcessAttempt(); status != 0 || stage != 0 || hr != 0 || f.results != 1 || f.starts != 1 || f.stops != 1 {
		t.Fatalf("synchronous completion status=%d stage=%d hr=%#x fixture=%+v", status, stage, hr, f)
	}
	f.pending = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src, err := openProcessLoopback(func() error {
		if f.submits == 2 {
			cancel()
		}
		return ctx.Err()
	})
	if src != nil || !errors.Is(err, context.Canceled) || f.results != 1 {
		t.Fatalf("cancelled activation returned %v, %v, fixture=%+v", src, err, f)
	}
	// Neither abandoned caller can return the handler's permit on behalf
	// of the system. Keep both pending until the third open is rejected.
	if status, _, _ := testProcessAttempt(); status != processPending {
		t.Fatalf("second pending activation status=%d", status)
	}
	if status, stage, _ := testProcessAttempt(); status != processLimit || stage != processHandler || f.submits != 3 {
		t.Fatalf("missing activation limit status=%d stage=%d fixture=%+v", status, stage, f)
	}
	if live := testProcessComplete(); live != 0 || f.results != 1 || f.clients != 0 {
		t.Fatalf("late callbacks retained %d handlers or consumed abandoned results: %+v", live, f)
	}
	f.pending = 0
	if status, _, _ := testProcessAttempt(); status != 0 || f.results != 2 {
		t.Fatalf("final release did not restore capacity: %d %+v", status, f)
	}
}

func TestProcessActivationBudget(t *testing.T) {
	f := installProcessFixture(t)
	testProcessFault(f, processInitialize, processUnsupported)
	f.pending = 2 // only the fresh Float32 client hangs
	var checks int
	start := time.Now()
	src, err := openProcessLoopback(func() error {
		if f.submits == 1 && f.results == 0 && checks == 0 {
			// Consume part of the shared budget before the retry.
			time.Sleep(750 * time.Millisecond)
		}
		if f.submits != 0 {
			checks++
		}
		return nil
	})
	elapsed := time.Since(start)
	if !errors.Is(err, errActivationTimeout) || src != nil || elapsed < 2*time.Second ||
		elapsed > 2600*time.Millisecond || checks < 10 || f.submits != 2 || f.results != 1 || f.formats != 1 || f.starts != 0 {
		t.Fatalf("open took %v (%d checkpoints), err=%v fixture=%+v", elapsed, checks, err, f)
	}
	if live := testProcessComplete(); live != 0 || f.clients != 0 || f.results != 1 {
		t.Fatalf("timeout consumed a late client: %d %+v", live, f)
	}
	// A completed request cannot win against cancellation before finish.
	f.pending = 0
	src, err = openProcessLoopback(func() error {
		if f.submits == 3 {
			return context.Canceled
		}
		return nil
	})
	if src != nil || !errors.Is(err, context.Canceled) || f.results != 1 {
		t.Fatalf("cancel after synchronous completion: %v %+v", err, f)
	}
}

func TestProcessDoubleHRESULT(t *testing.T) {
	f := installProcessFixture(t)
	if !testProcessInvalidOutputs() || f.submits != 0 {
		t.Fatal("bad output slots triggered activation or retained stale values")
	}
	var detail nativeCaptureError
	var pkt nativeCapturePacket
	layout := [...]uintptr{unsafe.Sizeof(detail), unsafe.Offsetof(detail.stage), unsafe.Offsetof(detail.hr), unsafe.Offsetof(detail.flags),
		unsafe.Sizeof(pkt), unsafe.Offsetof(pkt.frames), unsafe.Offsetof(pkt.flags), unsafe.Offsetof(pkt.device_position), unsafe.Offsetof(pkt.qpc_100ns)}
	t.Logf("capture error and packet [sizes, offsets] %v", layout)
	if layout != [...]uintptr{12, 0, 4, 8, 24, 0, 4, 8, 16} {
		t.Fatal("wrong cgo capture ABI")
	}
	const denied = 0x80070005
	for _, stage := range []uint32{processLoader, processHandler, processFTM, processSubmit, processResult, processActivate, processQuery,
		processInitialize, processSize, processService, processEvent, processSetEvent, processStart} {
		testProcessFault(f, stage, denied)
		status, got, hr := testProcessAttempt()
		if status != processDenied || got != stage || hr != denied || f.clients != 0 {
			t.Fatalf("stage=%d returned status=%d stage=%d hr=%#x fixture=%+v", stage, status, got, hr, f)
		}
	}
	for _, tc := range []struct{ stage, hr uint32 }{
		{processQuery, 0x80004002}, {processInitialize, 0x80070057}, {processActivate, processUnsupported},
		{processService, processUnsupported}, {processSize, processUnsupported},
	} {
		testProcessFault(f, tc.stage, tc.hr)
		submits := f.submits
		src, err := openProcessLoopback(t.Context().Err)
		if err == nil || src != nil || f.submits != submits+1 || f.clients != 0 {
			t.Fatalf("unexpected format retry at stage %d hr=%#x: %v %+v", tc.stage, tc.hr, err, f)
		}
	}
	testProcessFault(f, 0, 0)
	f.capacity = 96001
	if status, stage, _ := testProcessAttempt(); status <= 0 || stage != processSize || f.clients != 0 {
		t.Fatalf("oversize accepted: status=%d stage=%d fixture=%+v", status, stage, f)
	}
}

func TestProcessPacketFlags(t *testing.T) {
	f := installProcessFixture(t)
	open := func() captureSource {
		t.Helper()
		d, err := openProcessLoopback(t.Context().Err)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.close)
		if err := d.start(); err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := open()
	if err := d.wait(t.Context(), 0); !errors.Is(err, errCaptureWaitTimeout) || f.reads != 0 {
		t.Fatalf("wait read a packet or missed timeout: %v %+v", err, f)
	}
	var pcm [4]float32
	read := func(want error) capturePacket {
		t.Helper()
		pkt, err := d.read(pcm[:])
		if !errors.Is(err, want) || (err != nil && pkt != (capturePacket{})) {
			t.Fatalf("read got %+v, %v want %v", pkt, err, want)
		}
		return pkt
	}
	f.next_frames = 0
	read(errAgain)
	f.next_frames = 2
	testProcessFault(f, processGet, 0x08890001) // AUDCLNT_S_BUFFER_EMPTY
	read(errAgain)
	if f.releases != 0 {
		t.Fatal("released an empty packet")
	}
	testProcessFault(f, 0, 0)
	f.packet_flags = captureDiscontinuity
	pkt := read(nil)
	if pkt != (capturePacket{2, captureDiscontinuity, 0x123456789, 0x23456789a}) ||
		pcm != [4]float32{-1, 32767.0 / 32768, -.5, 0} || f.releases != 1 || f.released_frames != 2 {
		t.Fatalf("PCM16 packet %+v pcm=%v fixture=%+v", pkt, pcm, f)
	}
	f.null_data = 1
	f.packet_flags = captureSilent | captureTimestampError
	for range 2 {
		if pkt := read(nil); pkt != (capturePacket{frames: 2, flags: captureSilent | captureTimestampError}) || pcm != [4]float32{} {
			t.Fatalf("silent packet %+v pcm=%v", pkt, pcm)
		}
	}
	f.packet_flags = 0
	if pkt, err := d.read(pcm[:]); err == nil || pkt != (capturePacket{}) || f.releases != 4 || f.stops != 1 || f.clients != 0 {
		t.Fatalf("null audio packet %+v, %v, fixture=%+v", pkt, err, f)
	}
	d.close()
	d.close()
	f.null_data = 0
	testProcessFault(f, processInitialize, processUnsupported)
	d = open()
	if f.formats != 112 || f.submits != 3 || f.results != 3 {
		t.Fatalf("Float32 retry did not use fresh activation: %+v", f)
	}
	if pkt := read(nil); pkt.frames != 2 || pcm != [4]float32{0, 0, 0, .25} {
		t.Fatalf("Float32 packet %+v pcm=%v", pkt, pcm)
	}
	const invalidated = 0x88890004
	testProcessFault(f, processRelease, invalidated)
	read(errChanged)
	if f.releases != 6 || f.stops != 2 || f.clients != 0 || pcm != [4]float32{} {
		t.Fatalf("failed release delivered data: %v %+v", pcm, f)
	}
	d.close()
	for _, stage := range []uint32{processNext, processGet} {
		testProcessFault(f, stage, invalidated)
		d = open()
		read(errChanged)
		d.close()
		if f.releases != 6 {
			t.Fatalf("released without acquiring: %+v", f)
		}
	}
	testProcessFault(f, 0, 0)
	for _, duringGet := range []bool{false, true} {
		d = open()
		f.next_frames, f.frames = 3, 3
		if duringGet {
			f.next_frames = 2
		}
		if pkt, err := d.read(pcm[:]); err == nil || pkt != (capturePacket{}) || f.clients != 0 {
			t.Fatalf("undersize read returned %+v, %v, fixture=%+v", pkt, err, f)
		}
		reads := f.reads
		if _, err := d.read(pcm[:]); err == nil || f.reads != reads {
			t.Fatal("retried a rejected packet")
		}
		d.close()
	}
	if f.releases != 7 || f.released_frames != 0 || f.starts != f.stops {
		t.Fatalf("unpaired buffer or start: %+v", f)
	}
}

func TestProcessStartRevokedNative(t *testing.T) {
	f := installProcessFixture(t)
	var order []string
	cfg := CaptureConfig{Backend: CaptureBackendProcessLoopback, Hooks: CaptureHooks{
		AuthorizeStart: func() error {
			if f.clients != 1 || f.starts != 0 {
				t.Fatal("authorization before Prepared or after Start")
			}
			order = append(order, "authorize")
			return nil
		},
		EnterStart: func() (func(), bool) {
			order = append(order, "enter")
			return func() {
				if f.starts != 1 {
					t.Fatal("leave before Start")
				}
				order = append(order, "leave")
			}, true
		},
		ValidateAfterStart: func() error {
			order = append(order, "validate")
			return errCaptureRevoked
		},
		CheckActive: t.Context().Err,
		OnSamples:   func([]float32, bool) error { t.Fatal("samples after revocation"); return nil },
		OnGap:       func(uint64) error { t.Fatal("gap after revocation"); return nil },
	}}
	stats, err := cfg.Run(t.Context())
	if !errors.Is(err, errCaptureRevoked) || stats != (CaptureStats{}) || f.clients != 0 || f.reads != 0 || f.starts != 1 || f.stops != 1 ||
		len(order) != 4 || [4]string(order) != [4]string{"authorize", "enter", "leave", "validate"} {
		t.Fatalf("revoked during Start: %v, %v, stats=%+v fixture=%+v", order, err, stats, f)
	}
}
