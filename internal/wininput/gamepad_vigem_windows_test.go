package wininput

import (
	"bytes"
	"encoding/binary"
	"slices"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"

	"landremote/internal/input"
)

const (
	fakeListen = iota + 1
	fakeCancel
	fakeClose
)

type fakeBus struct {
	calls    []uint32
	bodies   [][]byte
	busy     uint32
	fail     uint32
	index    uint32
	feedback *atomic.Uint64
}

func (f *fakeBus) command(code uint32, b []byte) error {
	f.calls = append(f.calls, code)
	f.bodies = append(f.bodies, bytes.Clone(b))
	if code == f.fail {
		return windows.ERROR_ACCESS_DENIED
	}
	if code == vigemPlug && binary.LittleEndian.Uint32(b[4:]) <= f.busy {
		return windows.ERROR_INVALID_PARAMETER
	}
	if code == vigemIndex {
		binary.LittleEndian.PutUint32(b[8:], f.index)
	}
	return nil
}
func (f *fakeBus) listen(serial uint32, feedback *atomic.Uint64) error {
	f.feedback = feedback
	return f.command(fakeListen, []byte{byte(serial)})
}
func (f *fakeBus) cancel() error { return f.command(fakeCancel, nil) }
func (f *fakeBus) close() error  { return f.command(fakeClose, nil) }

func TestGamepadProbe(t *testing.T) {
	never := func(string) (vigemBus, error) { t.Fatal("opened without a unique live interface"); return nil, nil }
	for _, err := range []error{nil, windows.ERROR_NO_SUCH_DEVICE_INTERFACE} {
		bus, status := selectViGEm(nil, err, never)
		if bus != nil || status != (GamepadStatus{Reason: "vigembus_not_installed"}) {
			t.Fatalf("missing driver: %+v", status)
		}
	}
	if _, status := selectViGEm([]string{"one", "two"}, nil, never); status.Available {
		t.Fatal("ambiguous driver")
	}
	for _, fail := range []uint32{vigemVersion, 0} {
		f := &fakeBus{fail: fail}
		bus, status := selectViGEm([]string{"one"}, nil, func(string) (vigemBus, error) { return f, nil })
		if status.Available != (fail == 0) || (bus == nil) != (fail != 0) {
			t.Fatalf("runtime availability: %+v", status)
		}
		if bus != nil {
			bus.close()
		}
		if !slices.Equal(f.calls, []uint32{vigemVersion, fakeClose}) || !bytes.Equal(f.bodies[0], []byte{8, 0, 0, 0, 1, 0, 0, 0}) {
			t.Fatalf("non-probe actions: %x", f.calls)
		}
	}
}

func TestGamepadRuntimeProbe(t *testing.T) {
	status := ProbeGamepad()
	t.Logf("runtime probe: %+v", status)
	if status.Available != (status.Reason == "") {
		t.Fatal("unexplained availability")
	}
}

func TestGamepadX360ABIAndClose(t *testing.T) {
	f := &fakeBus{busy: 1}
	d, err := createX360(f)
	if err != nil {
		t.Fatal(err)
	}
	f.feedback.Store(0x1234aabb)
	if seq, lo, hi, err := d.(input.GamepadFeedback).Rumble(); err != nil || seq != 0x1234 || lo != 0xaa || hi != 0xbb {
		t.Fatal("motor order or sequence")
	}
	if d.Report(input.GamepadState{Buttons: 3}) != input.ErrEvent {
		t.Fatal("accepted malformed input")
	}
	if d.(*vigemTarget).ReportIf(input.GamepadState{LX: 123}, func() bool { return false }) != input.ErrPaused {
		t.Fatal("revoked native report")
	}
	if err := d.Report(input.GamepadState{Buttons: 0x8031, LT: 1, RT: 255, LX: -32768, LY: 32767, RX: -1, RY: 257, ButtonRevision: 23}); err != nil {
		t.Fatal(err)
	}
	if d.Close() != nil || d.Close() != nil || d.Neutralize() == nil {
		t.Fatal("close not final")
	}
	want := []uint32{vigemPlug, vigemPlug, vigemReady, vigemIndex, vigemSubmit, fakeListen, vigemSubmit, vigemSubmit, fakeCancel, vigemUnplug, fakeClose}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("target lifecycle %x", f.calls)
	}
	neutral := make([]byte, 20)
	neutral[0], neutral[4] = 20, 2
	report := []byte{20, 0, 0, 0, 2, 0, 0, 0, 0x31, 0x80, 1, 255, 0, 128, 255, 127, 255, 255, 1, 1}
	if !bytes.Equal(f.bodies[6], report) || !bytes.Equal(f.bodies[4], neutral) || !bytes.Equal(f.bodies[7], neutral) ||
		!bytes.Equal(f.bodies[9], []byte{8, 0, 0, 0, 2, 0, 0, 0}) {
		t.Fatalf("XUSB report or cleanup %x", f.bodies)
	}
}

func TestGamepadPartialCreationAndRemoval(t *testing.T) {
	full := &fakeBus{index: 4}
	if d, err := createX360(full); err == nil || d != nil || !slices.Contains(full.calls, vigemUnplug) {
		t.Fatal("unassigned target published or not removed")
	}
	for _, fail := range []uint32{vigemPlug, vigemReady, vigemIndex, vigemSubmit, fakeListen, vigemUnplug, fakeCancel, fakeClose} {
		f := &fakeBus{fail: fail}
		d, err := createX360(f)
		if fail == vigemUnplug || fail == fakeCancel || fail == fakeClose {
			if err != nil || d.Close() == nil {
				t.Fatalf("cleanup failure %x not surfaced", fail)
			}
		} else if err == nil || d != nil {
			t.Fatalf("partial creation %x exposed", fail)
		}
		if f.calls[len(f.calls)-1] != fakeClose || slices.Contains(f.calls, vigemUnplug) != (fail != vigemPlug) {
			t.Fatalf("wrong target removed after %x: %x", fail, f.calls)
		}
	}
}
