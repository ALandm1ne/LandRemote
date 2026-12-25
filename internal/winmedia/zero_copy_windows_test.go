//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Repeating an independently decodable synthetic AU lets the test stop the
// sender during resize and resume at an IDR after a decoder replacement.
func viewerIDR(t *testing.T, y byte) []byte {
	t.Helper()
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	const w, h = 320, 240
	enc, err := openEncoder(w, h, 30, 4*Mbps, false)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.close()
	raw, out := make([]byte, FrameBytes(w, h)), make([]byte, MaxAU)
	for i := range raw {
		raw[i] = 128
		if i < w*h {
			raw[i] = y
		}
	}
	for i := range 60 {
		if _, err := enc.push(raw, int64(i)*10000000/30, i == 0); err != nil {
			t.Fatal(err)
		}
		n, _, err := enc.pop(out)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			continue
		}
		header, err := enc.header()
		if err != nil {
			t.Fatal(err)
		}
		var norm normalizer
		if err := norm.header(header); err != nil {
			t.Fatal(err)
		}
		au, err := norm.sample(out[:n])
		if err != nil || !Keyframe(au) {
			t.Fatalf("expected synthetic IDR, err=%v", err)
		}
		return au
	}
	t.Fatal("encoder produced no IDR")
	return nil
}

func TestZeroCopySliceAndAperture(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	w, err := testHiddenViewer(ViewerControlSim)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if ok, err := testSliceAperture(w); err != nil {
		t.Fatal(err)
	} else if !ok {
		t.Skip("hardware video processor unavailable")
	}
}

func TestZeroCopyViewer(t *testing.T) {
	tag := FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{3}}
	tagged, err := AttachFrameTag(viewerIDR(t, 120), tag)
	if err != nil {
		t.Fatal(err)
	}
	blank := viewerIDR(t, 24)
	for _, scenario := range []string{"resize and pause", "system sample fallback", "close with lease", "pixel consumer", "no shared device"} {
		t.Run(scenario, func(t *testing.T) {
			runtime.LockOSThread() // inspect native lease balance after sink teardown
			defer runtime.UnlockOSThread()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			const burst = 12
			samples := make(chan Sample, burst)
			var stamp uint32
			feed := func(au []byte) {
				for range burst {
					stamp += 3000
					samples <- Sample{Data: au, Stamp: stamp}
				}
			}
			feed(tagged)
			var w *window
			open := func(mode ViewerMode) (*window, error) {
				var err error
				w, err = testHiddenViewer(mode)
				if err == nil && scenario == "no shared device" {
					testDisableSharedDevice(w)
				}
				return w, err
			}
			var stats ViewerStats
			var resized, repainted, lost, requested bool
			var before uint64
			var unavailable string
			done := errors.New("observed expected output")
			ctl := SinkControl{Mode: ViewerControlSim, MetadataOnly: scenario != "pixel consumer"}
			ctl.ViewerStats = func(s ViewerStats) { stats = s }
			ctl.Visibility = func(visible bool) error {
				if !visible {
					lost = true
					if testOutstandingLeases() != 0 {
						t.Fatal("revoked receipt while retaining old decoder lease")
					}
				} else if resized && !repainted {
					if w.stats(0).ZeroCopyPresents <= before || w.surfaceTag != tag || testOutstandingLeases() != 1 {
						t.Fatal("visibility renewed before the retained picture was presented")
					}
					repainted = true
					if scenario == "system sample fallback" {
						testNextSystemSample()
						feed(tagged)
					} else {
						feed(blank)
					}
				}
				return nil
			}
			ctl.RequestKey = func() {
				if !lost || testOutstandingLeases() != 0 {
					t.Fatal("decoder restarted before retiring the old picture")
				}
				requested = true
			}
			ctl.Frame = func(pixels []byte, shown bool, got FrameTag, controllable bool) error {
				if !shown {
					t.Fatal("hidden test backbuffer did not present")
				}
				if unavailable != "" {
					return done
				}
				if scenario == "pixel consumer" || scenario == "no shared device" || requested {
					if len(pixels) != FrameBytes(320, 240) || pixels[0] < 116 || pixels[0] > 124 || !controllable || got != tag {
						t.Fatalf("byte frame length=%d luma=%v controllable=%t tag=%+v", len(pixels), pixels[:min(1, len(pixels))], controllable, got)
					}
					return done
				}
				if pixels != nil {
					t.Fatal("surface path delivered CPU pixels")
				}
				if !controllable {
					if !repainted || !lost || w.hasSurface || testOutstandingLeases() != 0 {
						t.Fatal("untagged output did not retire the tagged lease and receipt")
					}
					return done
				}
				if got != tag || w.surfaceTag != tag || testOutstandingLeases() != 1 {
					t.Fatal("wrong retained picture or lease count")
				}
				if scenario == "close with lease" {
					return done
				}
				if !resized {
					for len(samples) > 0 {
						<-samples
					}
					before = w.stats(0).ZeroCopyPresents
					resized = testResizeViewer(w)
					if !resized {
						t.Fatal("resize did not invalidate pointer geometry")
					}
				}
				return nil
			}
			err := runSink(ctx, true, samples, ctl, func(s string) {
				t.Log(s)
				if ctl.MetadataOnly && scenario != "no shared device" && strings.Contains(s, "zero-copy=false") {
					unavailable = s
				}
			}, open)
			if !errors.Is(err, done) || testOutstandingLeases() != 0 {
				t.Fatalf("sink returned %v, outstanding leases %d", err, testOutstandingLeases())
			}
			if unavailable != "" {
				t.Skip(unavailable)
			}
			if (scenario == "resize and pause" || scenario == "system sample fallback") && (!repainted || !lost || stats.ZeroCopyPresents < 2) {
				t.Fatalf("missing retained presentation or retirement: %+v", stats)
			}
			switch scenario {
			case "resize and pause", "close with lease":
				if stats.ZeroCopyPresents == 0 || stats.CPUStagingReads != 0 || stats.CPUStagingUploads != 0 || stats.FallbackPresents != 0 {
					t.Fatalf("surface path used CPU pixels: %+v", stats)
				}
			case "system sample fallback", "pixel consumer", "no shared device":
				if requested != (scenario == "system sample fallback") || stats.CPUStagingUploads == 0 || stats.FallbackPresents == 0 {
					t.Fatalf("missing byte presentation: %+v", stats)
				}
			}
		})
	}
}
