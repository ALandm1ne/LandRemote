//go:build windows && cgo

package winmedia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"landremote/internal/av1"
	"landremote/internal/hostaccess"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Test-only D3D11 callers keep synthetic input independent of the encoder's
// upload texture and avoid adding fixture entry points to the shipping ABI.
func d3dMethod(object unsafe.Pointer, slot int) uintptr {
	return (*(*[64]uintptr)(*(*unsafe.Pointer)(object)))[slot]
}
func releaseD3D(object unsafe.Pointer) {
	syscall.SyscallN(d3dMethod(object, 2), uintptr(object))
}
func testNV12Texture(t *testing.T, device unsafe.Pointer, w, h int, raw []byte) unsafe.Pointer {
	t.Helper()
	// Match the capture video processor's default NV12 render target.
	desc := [11]uint32{uint32(w), uint32(h), 1, 1, 103, 1, 0, 0, 0x20, 0, 0}
	initial := struct {
		data         *byte
		pitch, slice uint32
	}{&raw[0], uint32(w), 0}
	var tex unsafe.Pointer
	hr, _, _ := syscall.SyscallN(d3dMethod(device, 5), uintptr(device), uintptr(unsafe.Pointer(&desc)),
		uintptr(unsafe.Pointer(&initial)), uintptr(unsafe.Pointer(&tex)))
	runtime.KeepAlive(raw)
	if int32(hr) < 0 {
		t.Fatalf("CreateTexture2D(NV12): %#x", uint32(hr))
	}
	return tex
}

func nvTestEncoder(t *testing.T, w, h, fps int, device unsafe.Pointer) *transform {
	t.Helper()
	e, err := openNVEncoder(w, h, fps, 20*Mbps, 52, device)
	if errors.Is(err, errNVENCUnsupported) && device == nil {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNVENCRoundTrip(t *testing.T) {
	for _, size := range [][3]int{{1280, 720, 60}, {2560, 1600, 120}} {
		w, h, fps := size[0], size[1], size[2]
		t.Run(fmt.Sprintf("%dx%d@%d", w, h, fps), func(t *testing.T) {
			if err := start(); err != nil {
				t.Fatal(err)
			}
			defer stop()
			owner := nvTestEncoder(t, w, h, fps, nil)
			defer owner.close()
			enc, err := openEncoderWithDevice(w, h, fps, 20*Mbps, true, 52, owner.device)
			if err != nil {
				t.Fatal(err)
			}
			defer enc.close()
			if !enc.supportsZeroCopy(owner.device) {
				t.Fatal(enc.Name)
			}
			dec, err := openCodec(false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer dec.close()
			header, err := enc.header()
			if err != nil {
				t.Fatal(err)
			}
			norm := normalizer{maxLevel: 52}
			if err := norm.header(header); err != nil || len(norm.sps) < 4 || len(norm.pps) == 0 || norm.sps[3] != 52 {
				t.Fatalf("SPS/PPS %x: %v", header, err)
			}
			pattern := func(left, right, uv byte) []byte {
				b := make([]byte, FrameBytes(w, h))
				raster := append(bytes.Repeat([]byte{left}, w/2), bytes.Repeat([]byte{right}, w/2)...)
				for y := 0; y < h; y++ {
					copy(b[y*w:], raster)
				}
				for i := w * h; i < len(b); i++ {
					b[i] = uv
				}
				return b
			}
			cpu := pattern(48, 165, 98)
			gpu := pattern(190, 73, 146)
			tex := testNV12Texture(t, owner.device, w, h, gpu)
			defer releaseD3D(tex)
			au, pixels := make([]byte, MaxAU), make([]byte, len(cpu))
			const step = int64(200000)
			var stats captureStats
			seen := map[int]bool{}
			session := enc.nv
			for i := 0; i < 18; i++ {
				if i == 6 {
					ok, err := enc.reconfigure(fps/2, 12*Mbps)
					if !ok || err != nil || enc.nv != session {
						t.Fatalf("live reconfigure: %v %v", ok, err)
					}
				}
				key := i == 0 || i == 10
				ts := int64(i) * step
				var ok bool
				if i >= 3 && i < 13 {
					ok, err = enc.pushSurface(tex, ts, key, &stats)
				} else {
					ok, err = enc.push(cpu, ts, key)
				}
				if !ok || err != nil {
					t.Fatalf("frame %d submit: %v %v", i, ok, err)
				}
				if i == 0 {
					n, _, err := enc.pop(au[:1])
					if err == nil || n <= 1 {
						t.Fatal("short pop discarded AU", n, err)
					}
				}
				n, stamp, err := enc.pop(au)
				if err != nil || n == 0 || stamp != ts || Keyframe(au[:n]) != key {
					t.Fatalf("immediate AU %d: n=%d stamp=%d key=%v err=%v", i, n, stamp, Keyframe(au[:n]), err)
				}
				units, err := splitAnnexB(au[:n])
				if err != nil {
					t.Fatal(err)
				}
				var vcl, sps, pps bool
				for _, u := range units {
					switch u[0] & 31 {
					case 1, 5:
						vcl = true
					case 7:
						sps = true
					case 8:
						pps = true
					}
				}
				if !vcl || key && !(sps && pps) {
					t.Fatalf("incomplete AU at %d", i)
				}
				if ok, err = dec.push(au[:n], ts, key); !ok || err != nil {
					t.Fatal("decoder submit", ok, err)
				}
				if n, _, err := enc.pop(au); n != 0 || err != nil {
					t.Fatal("queue did not empty", n, err)
				}
				for {
					f, err := dec.popFrame(pixels)
					if err != nil {
						t.Fatal(err)
					}
					if f.n == 0 {
						break
					}
					if f.w != w || f.h != h || f.n != len(cpu) {
						t.Fatal("decoded size", f)
					}
					index := int(f.ts / step)
					want := cpu
					if index >= 3 && index < 13 {
						want = gpu
					}
					for _, at := range []int{h/2*w + w/4, h/2*w + 3*w/4, w*h + w/2, w*h + w/2 + 1} {
						delta := int(pixels[at]) - int(want[at])
						if delta < -8 || delta > 8 {
							t.Fatalf("frame %d pixel %d got %d want %d", index, at, pixels[at], want[at])
						}
					}
					seen[index] = true
				}
			}
			for _, i := range []int{0, 1, 3, 6, 10, 13} {
				if !seen[i] {
					t.Fatalf("missing decoded frame %d: %v", i, seen)
				}
			}
			t.Logf("%s: SPS/PPS level %d; 18 immediate AUs, zc=%d, %d decoded; live %d->%d fps, 20->12 Mbps, forced IDR at frame 10", enc.Name, norm.sps[3], stats.zeroCopy, len(seen), fps, fps/2)
		})
	}
}

type nvFixtureCapture struct {
	syntheticDesktop
	device             unsafe.Pointer
	texture            unsafe.Pointer
	deliver            bool
	cpu                bool
	gpuGrabs, cpuGrabs int
}

func (c *nvFixtureCapture) d3dDevice() unsafe.Pointer { return c.device }
func (c *nvFixtureCapture) grabSurface(raw []byte, w, h, timeout int, wantGPU bool) (bool, unsafe.Pointer, error) {
	if !wantGPU || c.cpu {
		c.cpuGrabs++
		fresh, err := c.grab(raw, w, h)
		return fresh, nil, err
	}
	c.gpuGrabs++
	fresh := c.deliver
	c.deliver = false
	if fresh {
		return true, c.texture, nil
	}
	return false, nil, nil
}

func TestNVENCPipelineRuntimeFallback(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	owner := nvTestEncoder(t, Width, Height, 60, nil)
	defer owner.close()
	raw := make([]byte, rawSize)
	Pattern(raw, 72)
	good := testNV12Texture(t, owner.device, Width, Height, raw)
	defer releaseD3D(good)
	bad := testNV12Texture(t, owner.device, Width/2, Height, raw)
	defer releaseD3D(bad)
	c := &nvFixtureCapture{syntheticDesktop: syntheticDesktop{w: Width, h: Height, pixel: 110},
		device: owner.device, texture: good, deliver: true}
	active := true
	backend := desktopBackend{open: func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return c, nil },
		observeDesktop: ordinaryClassifier(&active)}
	var frames int
	var names []string
	var force atomic.Bool
	var fps atomic.Uint32
	fps.Store(60)
	ctl := SourceControl{HostControlsAvailable: func() bool { return true }, FPSCap: &fps,
		OnMediaStatus: func(s ActiveMediaStatus) {
			if len(names) == 0 || names[len(names)-1] != s.EncoderName {
				names = append(names, s.EncoderName)
			}
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	err := runSourceWithBackend(ctx, "desktop", &force, func(s Sample) error {
		frames++
		if len(names) > 1 {
			if !Keyframe(s.Data) {
				t.Fatal("MFT recovery needs an IDR")
			}
			if c.cpuGrabs > 1 {
				return context.Canceled
			}
			return nil
		}
		switch frames {
		case 1:
			if !Keyframe(s.Data) {
				t.Fatal("expected initial GPU IDR")
			}
		case 4:
			// One delivery, two trailing frames, then a static keepalive.
			if c.cpuGrabs != 0 || c.gpuGrabs < 4 {
				t.Fatal("GPU repeats unexpectedly read CPU input", c.cpuGrabs, c.gpuGrabs)
			}
			c.cpu = true
		case 5:
			c.cpu = false
			c.texture, c.deliver = bad, true // valid COM object with incompatible dimensions
		}
		return nil
	}, func(line string) { t.Log(line) }, ctl, nil, backend)
	if !errors.Is(err, context.Canceled) || len(names) != 2 || names[0] != "hardware (NVENC)" ||
		!strings.Contains(names[1], "MFT") || c.cpuGrabs < 2 {
		t.Fatal(frames, names, c.cpuGrabs, err)
	}
}
func TestNVENCLevelAndRateLimit(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, level := range []int{42, 0} {
		enc, err := openNVEncoder(1280, 720, 60, 150*Mbps, level, nil)
		if errors.Is(err, errNVENCUnsupported) {
			t.Skip(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer enc.close()
			header, err := enc.header()
			var n normalizer
			if err != nil {
				t.Fatal(err)
			}
			if err = n.header(header); err != nil || len(n.sps) < 4 {
				t.Fatal("invalid SPS", err)
			}
			if level == 42 && (n.sps[3] != 42 || enc.bitrateLimit != 62_500_000) {
				t.Fatalf("level=%d limit=%d", n.sps[3], enc.bitrateLimit)
			}
			if ok, err := enc.reconfigure(30, MaxBitrate); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if ok, err := enc.push(make([]byte, rawSize), 0, true); !ok || err != nil {
				t.Fatal(ok, err)
			}
			au := make([]byte, MaxAU)
			if size, _, err := enc.pop(au); err != nil || !Keyframe(au[:size]) {
				t.Fatal(size, err)
			}
		}()
	}
}
func TestNVENCReopen(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	raw := make([]byte, rawSize)
	Pattern(raw, 123)
	au := make([]byte, MaxAU)
	for i := 0; i < 5; i++ {
		func() {
			enc := nvTestEncoder(t, Width, Height, 60, nil)
			defer enc.close()
			if ok, err := enc.push(raw, 0, true); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if n, _, err := enc.pop(au); err != nil || !Keyframe(au[:n]) {
				t.Fatal(n, err)
			}
		}()
	}
	t.Log("5 open/encode/close cycles")
}

func TestNVENCFallback(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	proc := windows.NewLazySystemDLL("d3d11.dll").NewProc("D3D11CreateDevice")
	var warp unsafe.Pointer
	hr, _, _ := proc.Call(0, 5, 0, 0, 0, 0, 7, uintptr(unsafe.Pointer(&warp)), 0, 0)
	if int32(hr) < 0 {
		t.Fatalf("create WARP device: %#x", uint32(hr))
	}
	defer releaseD3D(warp)
	for _, hw := range []bool{false, true} {
		if fallback, err := (streamFormat{codec: "av1"}).openEncoderWithDevice(Width, Height, FPS, 8*Mbps, hw, 0, warp); err == nil {
			fallback.close()
			t.Fatalf("AV1 selected %s on WARP (allowHW=%t)", fallback.Name, hw)
		}
		e, err := openEncoderWithDevice(Width, Height, 60, 12*Mbps, hw, 52, warp)
		if err != nil {
			t.Fatal(err)
		}
		if e.nv != nil || !hw && !strings.HasPrefix(e.Name, "software") {
			e.close()
			t.Fatal(e.Name)
		}
		t.Logf("allowHW=%t WARP: %s", hw, e.Name)
		e.close()
	}
}

func nvAV1Encoder(t *testing.T, device unsafe.Pointer) *transform {
	t.Helper()
	enc, err := (streamFormat{codec: "av1"}).openEncoderWithDevice(Width, Height, FPS, 8*Mbps, true, 0, device)
	if errors.Is(err, errNVENCUnsupported) && device == nil {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if enc.nv == nil || enc.device == nil || enc.bgra || enc.Level != 0 || enc.bitrateLimit != 300*Mbps ||
		(device != nil && !enc.supportsZeroCopy(device)) {
		enc.close()
		t.Fatal("AV1 encoder contract", enc.Name)
	}
	return enc
}

type av1Sample struct {
	data []byte
	ts   int64
	key  bool
}

func encodeAV1Samples(t *testing.T, enc *transform) []av1Sample {
	t.Helper()
	raw := make([]byte, rawSize)
	Pattern(raw, 42)
	tex := testNV12Texture(t, enc.device, Width, Height, raw)
	defer releaseD3D(tex)
	if ok, err := enc.push(raw[:rawSize-1], 0, true); ok || err == nil {
		t.Fatal("accepted short NV12 upload")
	}
	session := enc.nv
	var stats captureStats
	var samples []av1Sample
	var ts int64
	buf := make([]byte, MaxAU)
	for i := range 16 {
		if i == 4 {
			ok, err := enc.reconfigure(30, 600_000)
			if !ok || err != nil || enc.nv != session || enc.FPS != 30 || enc.targetBitrate != 600_000 {
				t.Fatal("AV1 live reconfigure", ok, err)
			}
			t.Log("live NVENC reconfigure 60 -> 30 fps, 8 Mbps -> 600 kbps")
		}
		force := i == 0 || i == 6
		surface := i >= 3 && i < 10
		var ok bool
		var err error
		if surface {
			ok, err = enc.pushSurface(tex, ts, force, &stats)
		} else {
			Pattern(raw, uint32(i))
			ok, err = enc.push(raw, ts, force)
		}
		if !ok || err != nil {
			t.Fatalf("frame %d submit: %v %v", i, ok, err)
		}
		n, stamp, err := enc.pop(buf)
		if err != nil || stamp != ts || n == 0 {
			t.Fatalf("frame %d immediate output: bytes=%d ts=%d err=%v", i, n, stamp, err)
		}
		tu := buf[:n]
		key, usable := av1.InspectKeyFrame(tu)
		if err := av1.ValidateTemporalUnit(tu); err != nil || key != usable || key != force {
			t.Fatalf("frame %d key=%v usable=%v err=%v prefix=%x", i, key, usable, err, tu[:min(n, 100)])
		}
		if key {
			t.Logf("frame %d surface=%v, %d-byte AV1 sequence header + key", i, surface, n)
		}
		tag := FrameTag{Epoch: 7, Serial: uint64(i + 1), Proof: [16]byte{9, 7, 5}}
		tagged, err := AttachFrameTagForCodec("av1", tu, tag)
		if err != nil {
			t.Fatal(err)
		}
		clean, got, found, err := ExtractFrameTagForCodec("av1", tagged)
		if err != nil || !found || got != tag || !bytes.Equal(clean, tu) {
			t.Fatal("AV1 receipt round trip", got, found, err)
		}
		samples = append(samples, av1Sample{clean, ts, key})
		ts += 10_000_000 / int64(enc.FPS)
	}
	if stats.zeroCopy != 7 {
		t.Fatal("AV1 surface submissions", stats.zeroCopy)
	}
	return samples
}

func TestNVENCAV1EncodeMain(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	enc := nvAV1Encoder(t, nil)
	defer enc.close()
	other := nvAV1Encoder(t, nil)
	defer other.close()
	foreign := testNV12Texture(t, other.device, Width, Height, make([]byte, rawSize))
	defer releaseD3D(foreign)
	if ok, err := enc.pushSurface(foreign, 0, true, nil); err == nil || ok {
		t.Fatal("accepted texture from another D3D11 device")
	}
	encodeAV1Samples(t, enc)
}

func TestNVENCAV1RoundTrip(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	owner := nvAV1Encoder(t, nil)
	defer owner.close()
	enc := nvAV1Encoder(t, owner.device)
	defer enc.close()
	samples := encodeAV1Samples(t, enc)
	dec, err := (streamFormat{codec: "av1"}).openSurfaceDecoder(owner.device)
	if err != nil {
		if strings.Contains(err.Error(), "0xc00d5212") {
			caps, probeErr := ProbeHardwareCapabilities()
			if probeErr == nil && !caps.Codecs[CodecAV1].DecodeHardware {
				t.Skipf("%v: %v", err, caps.Codecs[CodecAV1].Notes)
			}
		}
		t.Fatal(err)
	}
	defer dec.close()
	t.Log(dec.Name)
	// Require both the CPU-uploaded key and the forced surface key through
	// DXVA. Later pictures allow for a decoder with internal buffering.
	sent, received := 0, 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && received < 8; {
		if sent < len(samples) {
			s := samples[sent]
			if ok, err := dec.push(s.data, s.ts, s.key); err != nil {
				t.Fatal(err)
			} else if ok {
				sent++
			}
		}
		var lease surfaceLease
		f, err := dec.readFrame(nil, &lease)
		if err != nil {
			t.Fatal(err)
		}
		if f.n == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		dxva := lease.texture != nil && lease.sample != nil && lease.upload == nil
		releaseSurface(&lease)
		if !dxva || !f.surface || f.w != Width || f.h != Height || f.ts != samples[received].ts {
			t.Fatalf("frame %d: DXVA=%v %+v", received, dxva, f)
		}
		received++
	}
	if received < 8 || dec.stagingReads() != 0 {
		t.Fatalf("AV1 DXVA sent=%d received=%d staging=%d", sent, received, dec.stagingReads())
	}
	t.Logf("%d AV1 DXVA NV12 surfaces, no staging reads", received)
}

// Single temporal layer. Skip the SPS header and profile_tier_level, then
// read sps_seq_parameter_set_id and chroma_format_idc as unsigned Exp-Golomb.
func hevcChroma(t *testing.T, sps []byte) int {
	t.Helper()
	b, ok := unescapeRBSP(bytes.TrimRight(sps[2:], "\x00"))
	if !ok || len(b) < 14 || b[0]&14 != 0 {
		t.Fatalf("unexpected SPS %x", sps)
	}
	pos := 13 * 8
	bit := func() int {
		if pos >= len(b)*8 {
			t.Fatal("short SPS")
		}
		v := b[pos/8] >> (7 - pos%8) & 1
		pos++
		return int(v)
	}
	ue := func() int {
		zeros := 0
		for bit() == 0 {
			zeros++
			if zeros > 16 {
				t.Fatal("bad Exp-Golomb")
			}
		}
		x := 1
		for range zeros {
			x = x*2 + bit()
		}
		return x - 1
	}
	ue()
	chroma := ue()
	if chroma == 3 && bit() != 0 {
		t.Fatal("separate colour planes")
	}
	ue() // width
	ue() // height
	if bit() != 0 {
		for range 4 {
			ue()
		}
	} // conformance window
	if ue() != 0 || ue() != 0 {
		t.Fatal("non-8-bit SPS")
	}
	return chroma
}

func TestNVENCHEVCEncodeMain(t *testing.T) { testNVHEVC(t, false) }
func TestNVENCHEVCEncode444(t *testing.T)  { testNVHEVC(t, true) }

func testNVHEVC(t *testing.T, bgra bool) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	f := streamFormat{"hevc", bgra}
	e, err := f.openNVEncoder(Width, Height, FPS, 100*Mbps, 0, nil)
	if errors.Is(err, errNVENCUnsupported) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	header, err := e.header()
	n := normalizer{codec: "hevc"}
	if err != nil || n.header(header) != nil || len(n.sps) < 3 {
		t.Fatalf("header %x %v", header, err)
	}
	raw := make([]byte, f.inputBytes(Width, Height))
	want, format := 1, "NV12"
	if bgra {
		want, format = 3, "B8G8R8A8_UNORM / ARGB"
		for i := 0; i < len(raw); i += 8 {
			copy(raw[i:], []byte{0, 0, 255, 255, 255, 0, 0, 255})
		}
		if _, err := e.push(raw[:rawSize], 0, true); err == nil {
			t.Fatal("accepted NV12 size")
		}
	} else {
		Pattern(raw, 42)
	}
	if got := hevcChroma(t, n.sps); got != want {
		t.Fatalf("chroma_format_idc=%d, SPS %x", got, n.sps)
	}
	buf := make([]byte, MaxAU)
	for i := range 4 {
		key := i == 0 || i == 3
		if i == 2 {
			if ok, err := e.reconfigure(FPS, 300*Mbps); !ok || err != nil {
				t.Fatal("reconfigure", err)
			}
		}
		ts := int64(i+1) * 166667
		if ok, err := e.push(raw, ts, key); !ok || err != nil {
			t.Fatal("submit", err)
		}
		size, stamp, err := e.pop(buf)
		if err != nil || size == 0 || stamp != ts {
			t.Fatal(size, stamp, err)
		}
		au := buf[:size]
		if is, usable := InspectKeyFrame("hevc", au); is != key || usable != key {
			t.Fatalf("frame %d key=%v usable=%v", i, is, usable)
		}
		if key {
			units, _ := splitAnnexB(au)
			idr := false
			for _, u := range units {
				switch hevcType(u) {
				case 19, 20:
					idr = true
				case 33:
					if hevcChroma(t, u) != want {
						t.Fatal("output chroma changed")
					}
				}
			}
			if !idr {
				t.Fatal("missing IDR")
			}
			t.Logf("%s input, chroma_format_idc=%d, VPS/SPS/PPS/IDR, %d bytes", format, want, size)
		}
		tag := FrameTag{Epoch: 7, Serial: uint64(i + 1), Proof: [16]byte{9}}
		b, err := AttachFrameTagForCodec("hevc", au, tag)
		if err != nil {
			t.Fatal(err)
		}
		clean, got, ok, err := ExtractFrameTagForCodec("hevc", b)
		if err != nil || !ok || tag != got || !bytes.Equal(clean, au) {
			t.Fatal("receipt round trip", err)
		}
	}
}

func TestHEVCMFTEncoder(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	f := streamFormat{codec: "hevc"}
	e, err := f.openMFT(Width, Height, FPS, 8*Mbps, true, 0)
	if err != nil {
		if strings.Contains(err.Error(), "0xc00d5212") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	defer e.close()
	raw, buf := make([]byte, rawSize), make([]byte, MaxAU)
	var frame uint32
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		Pattern(raw, frame)
		if ok, err := e.push(raw, int64(frame)*166667, frame == 0); err != nil {
			t.Fatal(err)
		} else if ok {
			frame++
		}
		size, _, err := e.pop(buf)
		if err != nil {
			t.Fatal(err)
		}
		if size == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		header, err := e.header()
		if err != nil {
			t.Fatal(err)
		}
		norm := normalizer{codec: "hevc"}
		if err := norm.header(header); err != nil {
			t.Fatal(err)
		}
		au, err := norm.sample(buf[:size])
		if err != nil {
			t.Fatal(err)
		}
		if len(au) == 0 {
			continue
		}
		if _, usable := InspectKeyFrame("hevc", au); !usable {
			t.Fatal("missing MFT keyframe")
		}
		t.Logf("%s produced %d-byte HEVC keyframe", e.Name, len(au))
		return
	}
	t.Fatal("HEVC encoder did not produce output")
}

func TestHEVCSourcePattern444(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var force atomic.Bool
	var actual ActiveMediaStatus
	var encoderLine string
	tag := FrameTag{Epoch: 8, Serial: 12, Proof: [16]byte{12}}
	ctl := SourceControl{VideoCodec: "hevc", Chroma444: true,
		OnMediaStatus: func(s ActiveMediaStatus) { actual = s },
		Issue:         func() (FrameTag, bool) { return tag, true },
	}
	frames := 0
	err := SourceWithControl(ctx, "pattern", &force, func(s Sample) error {
		au, got, ok, err := ExtractFrameTagForCodec("hevc", s.Data)
		if err != nil || !ok || got != tag {
			t.Fatal("unbound HEVC frame", err)
		}
		if _, usable := InspectKeyFrame("hevc", au); !usable {
			t.Fatal("missing forced keyframe")
		}
		frames++
		if frames == 2 {
			return context.Canceled
		}
		force.Store(true)
		return nil
	}, func(s string) {
		t.Log(s)
		if strings.HasPrefix(s, "encoder:") {
			encoderLine = s
		}
	}, ctl)
	if errors.Is(err, errNVENCUnsupported) {
		t.Skip(err)
	}
	if !errors.Is(err, context.Canceled) || frames != 2 || actual.Codec != "hevc" || actual.Chroma != "4:4:4" || actual.H264Level != 0 {
		t.Fatal(frames, actual, err)
	}
	if !strings.HasPrefix(encoderLine, "encoder: "+actual.EncoderName+" [hevc 4:4:4] (") {
		t.Fatalf("encoder log disagrees with active media status: %q", encoderLine)
	}
}
