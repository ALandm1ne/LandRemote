//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

const (
	dxgiUnsupported      = 0x887a0004
	mfNoCodec            = 0xc00d5212
	mfInvalidType        = 0xc00d36b4
	mfUnsupportedD3DType = 0xc00d6d76
)

func checkPatternDevice(t *testing.T, hr uint32) {
	t.Helper()
	if hr == dxgiUnsupported {
		t.Skip("P010 texture unavailable")
	} else if hr != 0 {
		t.Fatalf("create P010 texture: %#x", hr)
	}
}

func TestHDRPattern(t *testing.T) {
	if hr := testHDRConversion(); hr == dxgiUnsupported {
		t.Skip("D3D11 video plane views unavailable")
	} else if hr != 0 {
		t.Fatalf("GPU color conversion HRESULT %#x", hr)
	}
}

func TestHDRCaptureTransitions(t *testing.T) {
	if hr := testHDRTransitions(); hr != 0 {
		t.Fatalf("capture transition HRESULT %#x", hr)
	}
}

type gradientCapture struct {
	syntheticDesktop
	device, texture unsafe.Pointer
	generation      uint64
}

func (g *gradientCapture) beginCaptureForFormat(exclude bool, ctl SourceControl, gen uint64) (input.CursorOwner, error) {
	if !ctl.hdr10() || gen == 0 {
		return 0, errors.New("missing selection")
	}
	g.generation = gen
	return g.beginCapture(exclude)
}
func (g *gradientCapture) d3dDevice() unsafe.Pointer { return g.device }
func (g *gradientCapture) grabSurface([]byte, int, int, int, bool) (bool, unsafe.Pointer, error) {
	return false, nil, errors.New("unexpected NV12 capture")
}
func (g *gradientCapture) grabColorSurface(_ int, gen uint64) (bool, unsafe.Pointer, error) {
	if gen != g.generation {
		return false, nil, errors.New("stale capture")
	}
	return true, g.texture, nil
}

// Drive the production source, capture-pacer, generation checks, bitstream
// validation and receipt insertion with GPU-resident synthetic pixels only.
func TestHDRP010Source(t *testing.T) {
	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			device, tex, hr := testP010Texture()
			checkPatternDevice(t, hr)
			defer testP010Free(device, tex)
			c := &gradientCapture{syntheticDesktop: syntheticDesktop{w: Width, h: Height}, device: device, texture: tex}
			backend := desktopBackend{
				open:           func(bool, hostaccess.Desktop, bool) (desktopCapture, error) { return c, nil },
				observeDesktop: func() (hostaccess.Desktop, string) { return hostaccess.UserDesktop, "" },
			}
			tag := FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{1}}
			ctl := SourceControl{VideoFormat: hdrSelection(codec), HostControlsAvailable: func() bool { return true },
				Issue: func() (FrameTag, bool) { return tag, true }}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := errors.New("three pictures delivered")
			var stream hdrStream
			var count int
			err := runSourceWithBackend(ctx, "desktop", &atomic.Bool{}, func(s Sample) error {
				_, err := stream.sample(codec, s.Data, Width, Height, MaxAU)
				if err != nil {
					return err
				}
				_, got, ok, err := ExtractFrameTagForCodec(codec, s.Data)
				if err != nil || !ok || got != tag {
					return errors.New("missing HDR frame proof")
				}
				count++
				if count == 3 {
					return done
				}
				return nil
			}, func(msg string) { t.Log(msg) }, ctl, nil, backend)
			var openErr hdrOpenError
			if count == 0 && errors.As(err, &openErr) && openErr.nvenc == dxgiUnsupported &&
				(openErr.mf == dxgiUnsupported || openErr.mf == mfNoCodec || openErr.mf == mfInvalidType) {
				t.Skip(err)
			}
			if !errors.Is(err, done) || count != 3 || c.closed != 1 {
				t.Fatalf("delivered %d pictures, closed %d: %v", count, c.closed, err)
			}
		})
	}
}

func TestHDRP010MF(t *testing.T) {
	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			if err := start(); err != nil {
				t.Skip(err)
			}
			defer stop()
			device, tex, hr := testP010Texture()
			checkPatternDevice(t, hr)
			defer testP010Free(device, tex)
			enc, hr := testOpenMF10(device, codec)
			switch hr {
			case dxgiUnsupported, mfNoCodec, mfInvalidType:
				t.Skipf("hardware P010 MFT unavailable: %#x", hr)
			case 0:
			default:
				t.Fatalf("open hardware P010 MFT: %#x", hr)
			}
			defer enc.close()
			var stream hdrStream
			out := make([]byte, MaxAU)
			sent, got := 0, 0
			for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
				if sent < 4 {
					accepted, err := enc.pushSurface(tex, int64(sent+1)*166667, sent == 0, nil)
					if err != nil {
						if sent == 0 && errors.Is(err, mediaStatus(mfUnsupportedD3DType)) {
							t.Skipf("MFT rejected GPU texture: %v", err)
						}
						t.Fatal(err)
					}
					if accepted {
						sent++
					}
				}
				n, ts, err := enc.pop(out)
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				got++
				if ts != int64(got)*166667 {
					t.Fatal("timestamp", ts)
				}
				if _, err = stream.sample(codec, out[:n], Width, Height, MaxAU); err != nil {
					t.Fatalf("picture %d: %v", got, err)
				}
				if got == 3 {
					return
				}
			}
			t.Fatalf("MFT accepted %d, delivered %d", sent, got)
		})
	}
}
