//go:build windows && cgo

package winmedia

import (
	"bytes"
	"encoding/json"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Real hardware, no display changes, capture session, picker or codec input.
// Check the caller's COM state, including the already initialized STA case.
func TestProbeHardwareCapabilities(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ole := windows.NewLazySystemDLL("ole32.dll")
	getApartment := ole.NewProc("CoGetApartmentType")
	apartment := func() [3]uint32 {
		var kind, qualifier uint32
		hr, _, _ := getApartment.Call(uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(&qualifier)))
		return [3]uint32{uint32(hr), kind, qualifier}
	}
	probe := func() HardwareCapabilities {
		t.Helper()
		before := apartment()
		caps, err := ProbeHardwareCapabilities()
		if err != nil {
			t.Fatal(err)
		}
		if after := apartment(); after != before {
			t.Fatalf("COM apartment changed from %v to %v", before, after)
		}
		for _, codec := range []VideoCodec{CodecH264, CodecHEVC, CodecAV1} {
			s, ok := caps.Codecs[codec]
			if !ok || (!s.EncodeHardware && !s.DecodeHardware && len(s.Notes) == 0) {
				t.Fatalf("%s: missing support or explanation", codec)
			}
			if s.EncodeHardware != (s.EncodeFormats != (CodecFormats{})) ||
				s.DecodeHardware != (s.DecodeFormats != (CodecFormats{})) ||
				(s.EncodeHardware || s.DecodeHardware) && s.BackendName == "" {
				t.Fatalf("%s: inconsistent report %+v", codec, s)
			}
		}
		for _, a := range caps.Adapters {
			if a.Description == "" {
				t.Error("adapter has no description")
			}
			for _, out := range a.Outputs {
				if out.ColorSpace == "" || out.ColorSpace == ColorHDR10 && !out.HDRCapable ||
					out.HDRCapable && !out.HDRCapabilityKnown ||
					out.MinLuminance < 0 || out.MaxLuminance < 0 {
					t.Errorf("invalid output %+v", out)
				}
			}
		}
		return caps
	}
	caps := probe()
	b, err := json.Marshal(caps)
	if err != nil || !json.Valid(b) || bytes.Contains(b, []byte("LUID")) {
		t.Fatalf("capabilities JSON failed validation or exposed local IDs (%v)", err)
	}
	t.Logf("hardware capabilities %s", b)

	// Repeat in an existing STA and check for sustained process handle
	// growth. Driver and runtime caches can move the count slightly.
	if hr, _, _ := ole.NewProc("CoInitializeEx").Call(0, windows.COINIT_APARTMENTTHREADED); int32(hr) >= 0 {
		defer windows.CoUninitialize()
	} else if uint32(hr) != uint32(windows.RPC_E_CHANGED_MODE) {
		t.Fatalf("CoInitializeEx failed with HRESULT 0x%08x", uint32(hr))
	}
	getHandles := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")
	handles := func() uint32 {
		var n uint32
		if ok, _, err := getHandles.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n))); ok == 0 {
			t.Fatal(err)
		}
		return n
	}
	probe()
	before := handles()
	for range 4 {
		probe()
	}
	after := handles()
	t.Logf("process handles across four additional probes %d -> %d", before, after)
	if after > before+16 {
		t.Errorf("possible probe handle leak (%d -> %d)", before, after)
	}
}

func TestHEVCSurfaceDecoderProbe(t *testing.T) {
	dec, err := ProbeDecoderSupport(nil)
	t.Logf("lr_open_surface_decoder_ex HEVC NV12=0x%08x AYUV=0x%08x", dec.NV12HRESULT, dec.AYUVHRESULT)
	if err != nil {
		t.Skip(err)
	}
	caps, err := ProbeHardwareCapabilities()
	if err != nil {
		t.Fatal(err)
	}
	got := caps.DecodeFormats()["hevc"]
	if dec.NV12HRESULT == 0 && !got.NV12 {
		t.Fatalf("opened HEVC NV12 surface decoder, but ProbeHardwareCapabilities omitted it: %+v", got)
	}
}
