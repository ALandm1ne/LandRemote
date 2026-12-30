//go:build windows && cgo

package winmedia

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAV1FormatConstraints(t *testing.T) {
	f := streamFormat{codec: "av1"}
	if f.maxFPS(3840, 2160, 42) != 240 || f.maxFPS(3842, 2160, 0) != 0 ||
		f.maxFPS(1280, 721, 0) != 0 || f.maxFPS(1280, 2162, 0) != 0 {
		t.Fatal("AV1 capture limits")
	}
	if enc, err := f.openEncoderWithDevice(Width, Height, FPS, 8*Mbps, false, 0, nil); err == nil {
		enc.close()
		t.Fatal("AV1 software encoding accepted")
	}
	f.bgra = true
	if enc, err := f.openNVEncoder(Width, Height, FPS, 8*Mbps, 0, nil); err == nil {
		enc.close()
		t.Fatal("AV1 BGRA accepted")
	}
	if err := SourceWithControl(t.Context(), "pattern", &atomic.Bool{}, nil, nil,
		SourceControl{VideoCodec: "av1", Chroma444: true}); err == nil {
		t.Fatal("AV1 4:4:4 source accepted")
	}
}

func TestAV1SourceAdaptive(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var userFPS, mode atomic.Uint32
	userFPS.Store(60)
	autoFPS, autoRate := uint32(90), uint32(600_000)
	var force atomic.Bool
	var s ActiveMediaStatus
	var tag = FrameTag{Epoch: 7, Proof: [16]byte{1, 2, 3}}
	ctl := SourceControl{
		VideoCodec: "av1", FPSCap: &userFPS, EncoderMode: &mode,
		AutoFPSCap:     func() uint32 { return autoFPS },
		AutoBitrateCap: func() uint32 { return autoRate },
		OnMediaStatus:  func(status ActiveMediaStatus) { s = status },
		Issue: func() (FrameTag, bool) {
			tag.Serial++
			return tag, true
		},
	}
	changed := false
	err := SourceWithControl(ctx, "pattern", &force, func(sample Sample) error {
		if s.EncoderName != "hardware (NVENC)" || s.Codec != "av1" || s.Chroma != "4:2:0" ||
			s.H264Level != 0 || s.MaxFPSForRes != MaxFPSCap {
			t.Fatal("unexpected source format", s)
		}
		clean, got, found, err := ExtractFrameTagForCodec("av1", sample.Data)
		if err != nil || !found || got != tag {
			t.Fatal("invalid AV1 source tag", got, err)
		}
		if tag.Serial == 1 {
			if !sourceKeyFrame("av1", clean) || s.EffectiveFPS != 60 || s.BitrateBps != 600_000 {
				t.Fatal("first AV1 sample", s)
			}
			autoFPS, autoRate = 30, 100_000
		} else if !changed && s.EffectiveFPS == 30 {
			if s.BitrateBps != MinAdaptiveBitrate {
				t.Fatal("adaptive floor", s)
			}
			changed = true
			force.Store(true)
		} else if changed && mode.Load() == EncoderModeAuto {
			if !sourceKeyFrame("av1", clean) {
				t.Fatal("missing forced key after adaptive change")
			}
			// An incompatible live preference must escape to the session layer.
			mode.Store(EncoderModeSoftware)
		}
		return nil
	}, func(line string) { t.Log(line) }, ctl)
	if errors.Is(err, errNVENCUnsupported) {
		t.Skip(err)
	}
	if !changed || err == nil || !strings.Contains(err.Error(), "AV1 encoding requires hardware NVENC") {
		t.Fatalf("AV1 software transition, status=%+v err=%v", s, err)
	}
}

// Exercise the native entry points without opening a display or capture session.
// An exact frame reaches the next guard (missing handle); every other size is
// rejected at the ABI before the handle or frame memory is dereferenced.
func TestNativeFrameBufferContract(t *testing.T) {
	for op, call := range map[string]func([]byte, int, int) (bool, error){"present": (&window{}).present, "recheck presentation": (&window{}).recheckPresented, "grab": (&capture{}).grab} {
		for _, size := range []int{0, rawSize - 1, rawSize + 1, rawSize} {
			var b []byte
			if size > 0 {
				b = make([]byte, size)
			}
			hresult := "0x80070057" // E_INVALIDARG
			if size == rawSize {
				hresult = "0x80004003"
			} // E_POINTER
			ok, err := call(b, Width, Height)
			if ok || err == nil || !strings.Contains(err.Error(), hresult) {
				t.Errorf("%s size %d: %v, %v", op, size, ok, err)
			}
		}
		for _, dims := range [][2]int{{1920, 1080}, {1919, 1080}, {0, 1080}, {1920, 1081}} {
			w, h := dims[0], dims[1]
			want := "0x80070057"
			if w == 1920 && h == 1080 {
				want = "0x80004003"
			}
			ok, err := call(make([]byte, w*h*3/2), w, h)
			if ok || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s %dx%d: %v, %v", op, w, h, ok, err)
			}
		}
	}
}

func TestCaptureTargetLossRequiresReselection(t *testing.T) {
	for _, err := range []error{captureStatus("grab", 0x80070578-(1<<32)), captureStatus("grab", 0x80000013-(1<<32)), captureStatus("grab", 0x8007139f-(1<<32))} {
		if !errors.Is(err, ErrSelectionRequired) {
			t.Fatal(err)
		}
	}
	if errors.Is(captureStatus("grab", 0x80004005-(1<<32)), ErrSelectionRequired) {
		t.Fatal("generic capture failure is not a selection result")
	}
}

func TestOpenMFT(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, enc := range []bool{true, false} {
		c, e := codec(enc)
		if e != nil {
			t.Fatal(e)
		}
		t.Log(c.Name)
		c.close()
	}
}

func TestNativePatternPixels(t *testing.T) {
	ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
	defer end()
	ch := make(chan Sample, 3)
	var force atomic.Bool
	out := make(chan error, 1)
	go func() {
		out <- Source(ctx, "pattern", &force, func(s Sample) error {
			select {
			case ch <- s:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(s string) { t.Log(s) })
	}()
	seen := map[uint32]bool{}
	e := Sink(ctx, false, ch, func(b []byte, _ bool) {
		v, ok := ReadCounter(b)
		if ok {
			seen[v] = true
		}
		if len(seen) >= 5 {
			end()
		}
	}, func(s string) { t.Log(s) })
	end()
	se := <-out
	if len(seen) < 5 {
		t.Fatalf("decoded counters %v, source %v, decoder %v", seen, se, e)
	}
}

func TestWGCCapabilityWithoutSelectingAnything(t *testing.T) {
	if e := start(); e != nil {
		t.Fatal(e)
	}
	defer stop()
	if e := captureSupported(); e != nil {
		t.Skipf("system picker unsupported here: %v", e)
	}
	t.Log("Windows reports WGC supported; no picker or capture session was opened")
}
func TestSoftwareCodecFallback(t *testing.T) {
	if e := start(); e != nil {
		t.Fatal(e)
	}
	defer stop()
	enc, e := openCodec(true, false)
	if e != nil {
		t.Fatal(e)
	}
	defer enc.close()
	dec, e := openCodec(false, false)
	if e != nil {
		t.Fatal(e)
	}
	defer dec.close()
	t.Log(enc.Name, "->", dec.Name)
	raw, compressed, pixels := make([]byte, rawSize), make([]byte, MaxAU), make([]byte, rawSize)
	var norm normalizer
	var seen = map[uint32]bool{}
	for i := 0; i < 30 && len(seen) < 3; i++ {
		Pattern(raw, uint32(i))
		ts := int64(i) * 10000000 / FPS
		_, e = enc.push(raw, ts, i == 0)
		if e != nil {
			t.Fatal(e)
		}
		for {
			n, sts, e := enc.pop(compressed)
			if e != nil {
				t.Fatal(e)
			}
			if n == 0 {
				break
			}
			header, e := enc.header()
			if e != nil {
				t.Fatal(e)
			}
			if e = norm.header(header); e != nil {
				t.Fatal(e)
			}
			data, e := norm.sample(compressed[:n])
			if e != nil {
				t.Fatal(e)
			}
			_, e = dec.push(data, sts, Keyframe(data))
			if e != nil {
				t.Fatal(e)
			}
			for {
				k, _, e := dec.pop(pixels)
				if e != nil {
					t.Fatal(e)
				}
				if k == 0 {
					break
				}
				if v, ok := ReadCounter(pixels); ok {
					seen[v] = true
				}
			}
		}
	}
	if len(seen) < 3 {
		t.Fatalf("software round trip had counters %v", seen)
	}
}

func TestNative1080pRoundTrip(t *testing.T) {
	for _, path := range []string{"default", "software", "hardware"} {
		t.Run(path, func(t *testing.T) { testResolutionRoundTrip(t, 1920, 1080, path) })
	}
}
func TestNative4KSoftwareDecodeRoundTrip(t *testing.T) {
	if c, err := openEncoderLevel(3840, 2160, 60, TargetBitrate(3840, 2160, 60), true, 51); err == nil {
		c.close()
		t.Fatal("encoder accepted unnegotiated 4K60")
	}
	for _, path := range []string{"software", "software-decoder"} {
		t.Run(path, func(t *testing.T) { testResolutionRoundTrip(t, 3840, 2160, path) })
	}
}
func testResolutionRoundTrip(t *testing.T, w, h int, path string) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	fps := CaptureFPS(w, h)
	enc, err := openEncoder(w, h, fps, TargetBitrate(w, h, fps), path != "software")
	if err != nil {
		t.Fatal(err)
	}
	defer enc.close()
	fps = enc.FPS
	softwareDec := strings.HasPrefix(path, "software")
	dec, err := openCodec(false, !softwareDec)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.close()
	t.Log(enc.Name, "->", dec.Name)
	if path == "hardware" && !strings.HasPrefix(dec.Name, "hardware") {
		if dec.hwFallback == 0xc00d5212 {
			t.Skip("no H.264 hardware MFT / compatible DXVA adapter")
		}
		t.Fatalf("hardware setup failed: %s", dec.Name)
	}
	if (path == "software" && !strings.HasPrefix(enc.Name, "software")) || (softwareDec && !strings.HasPrefix(dec.Name, "software")) {
		t.Fatal("software case selected a hardware transform")
	}
	raw := make([]byte, FrameBytes(w, h))
	au, pixels := make([]byte, MaxAU), make([]byte, rawSize)
	colors := [][3]byte{{58, 100, 184}, {122, 161, 99}, {196, 192, 145}}
	for y := 0; y < h; y++ {
		c := colors[3*y/h]
		for x := 0; x < w; x++ {
			raw[y*w+x] = c[0]
		}
		if y%2 == 0 {
			for x := 0; x < w; x += 2 {
				p := w*h + y/2*w + x
				raw[p], raw[p+1] = c[1], c[2]
			}
		}
	}
	var norm normalizer
	var pending []byte
	var pendingTS int64
	var sent int64
	var decoded int
	var lastTS int64
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if pending == nil {
			ok, err := enc.push(raw, sent*10_000_000/int64(fps), sent == 0)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				sent++
			}
			n, ts, err := enc.pop(au)
			if err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				header, err := enc.header()
				if err != nil {
					t.Fatal(err)
				}
				if err := norm.header(header); err != nil {
					t.Fatal(err)
				}
				pending, err = norm.sample(au[:n])
				if err != nil {
					t.Fatal(err)
				}
				if Keyframe(pending) && (len(norm.sps) < 4 || int(norm.sps[3]) > enc.Level) {
					t.Fatalf("invalid level in SPS %x", norm.sps)
				}
				pendingTS = ts
			}
		}
		if pending != nil {
			ok, err := dec.push(pending, pendingTS, Keyframe(pending))
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				pending = nil
			}
		}
		f, err := dec.popFrame(pixels)
		if err != nil {
			t.Fatal(err)
		}
		if f.n == 0 {
			continue
		}
		if f.w != w || f.h != h || f.n != len(raw) {
			t.Fatalf("decoded %dx%d, %d bytes, want %dx%d, %d bytes", f.w, f.h, f.n, w, h, len(raw))
		}
		if decoded == 0 && !f.needSpace {
			t.Fatal("undersized buffer accepted")
		}
		if f.needSpace {
			pixels = make([]byte, f.n)
			retry, err := dec.popFrame(pixels)
			f.needSpace = false
			f.surface = retry.surface
			if err != nil || retry != f {
				t.Fatalf("retry yielded %+v, %v, want the queued frame %+v", retry, err, f)
			}
		}
		if decoded == 0 {
			t.Logf("%dx%d@%d: SPS profile=%d level=%d, DXGI surface=%v", w, h, fps, norm.sps[1], norm.sps[3], f.surface)
		}
		if softwareDec && f.surface || path == "hardware" && strings.HasPrefix(dec.Name, "hardware DXVA") && !f.surface {
			t.Fatalf("wrong sample backing on %s: DXGI=%v", dec.Name, f.surface)
		}
		if decoded > 0 && f.ts <= lastTS {
			t.Fatal("non-advancing decoded frames")
		}
		lastTS = f.ts
		for i, y := range []int{0, h / 2, h - 1} {
			x := w / 2
			p := w*h + y/2*w + x
			got := [3]byte{pixels[y*w+x], pixels[p], pixels[p+1]}
			for j, v := range got {
				delta := int(v) - int(colors[i][j])
				if delta < -12 || delta > 12 {
					t.Errorf("row %d YUV = %v, want near %v", y, got, colors[i])
					break
				}
			}
		}
		decoded++
		if decoded == 3 {
			return
		}
	}
	t.Fatalf("only %d decoded frames after %d accepted inputs", decoded, sent)
}
