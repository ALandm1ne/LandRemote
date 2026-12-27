//go:build windows && cgo

package winaudio

import (
	"math"
	"slices"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/audio"
)

func TestFormatV2LayoutAndBounds(t *testing.T) {
	var f nativeFormatV2
	var info nativeCaptureInfoV2
	format := [...]uintptr{unsafe.Sizeof(f), unsafe.Offsetof(f.size), unsafe.Offsetof(f.version),
		unsafe.Offsetof(f.rate), unsafe.Offsetof(f.channels), unsafe.Offsetof(f.buffer_frames),
		unsafe.Offsetof(f.container_bits), unsafe.Offsetof(f.valid_bits), unsafe.Offsetof(f.channel_mask), unsafe.Offsetof(f.flags)}
	packet := [...]uintptr{unsafe.Sizeof(info), unsafe.Offsetof(info.size), unsafe.Offsetof(info.flags),
		unsafe.Offsetof(info.device_position), unsafe.Offsetof(info.qpc_100ns)}
	t.Logf("native format [size offsets...] = %v, capture info = %v", format, packet)
	if format != [...]uintptr{36, 0, 4, 8, 12, 16, 20, 24, 28, 32} || packet != [...]uintptr{24, 0, 4, 8, 16} {
		t.Fatal("unexpected native ABI")
	}

	for _, tc := range []struct {
		format nativeFormatV2
		layout audio.ChannelLayout
	}{
		{nativeFormatV2{36, 2, 8000, 1, 4000, 16, 16, 0, 16}, audio.Mono},
		{nativeFormatV2{36, 2, 44100, 2, 22050, 24, 24, 0, 16}, audio.StereoFLFR},
		{nativeFormatV2{36, 2, 48000, 2, 24000, 32, 32, 0, 21}, audio.StereoFLFR},
		{nativeFormatV2{36, 2, 48000, 6, 24000, 32, 24, 0x3f, 18}, audio.Surround51Back},
		{nativeFormatV2{36, 2, 96000, 6, 48000, 32, 32, 0x60f, 26}, audio.Surround51Side},
		{nativeFormatV2{36, 2, 192000, 8, 96000, 32, 32, 0x63f, 19}, audio.Surround71},
	} {
		s, err := parseStreamFormat(tc.format)
		if err != nil || s.layout != tc.layout || s.channels != tc.layout.Channels() || s.capacity != int(tc.format.buffer_frames) {
			t.Fatalf("accepted format %+v decoded as %+v, %v", tc.format, s, err)
		}
	}

	for i, invalidate := range []func(*nativeFormatV2){
		func(f *nativeFormatV2) { f.size-- },
		func(f *nativeFormatV2) { f.version = 1 },
		func(f *nativeFormatV2) { f.rate = 7999 },
		func(f *nativeFormatV2) { f.rate = 192001 },
		func(f *nativeFormatV2) { f.channels = 0 },
		func(f *nativeFormatV2) { f.channels = 9 },
		func(f *nativeFormatV2) { f.buffer_frames = 0 },
		func(f *nativeFormatV2) { f.buffer_frames = 24001 },
		func(f *nativeFormatV2) { f.buffer_frames = math.MaxUint32 },
		func(f *nativeFormatV2) { f.container_bits, f.valid_bits = 8, 8 },
		func(f *nativeFormatV2) { f.container_bits, f.valid_bits = 24, 20 },
		func(f *nativeFormatV2) { f.valid_bits = 24 }, // float
		func(f *nativeFormatV2) { f.flags, f.valid_bits = 18, 16 },
		func(f *nativeFormatV2) { f.flags, f.valid_bits = 18, 33 },
		func(f *nativeFormatV2) { f.channel_mask = 1 },
		func(f *nativeFormatV2) { f.channel_mask = 5 },
		func(f *nativeFormatV2) { f.flags = 3 },  // layout not confirmed
		func(f *nativeFormatV2) { f.flags = 17 }, // non-extensible with mask
		func(f *nativeFormatV2) { f.flags = 31 }, // closest + autoconvert
		func(f *nativeFormatV2) { f.flags = math.MaxUint32 },
	} {
		bad := nativeFormatV2{36, 2, 48000, 2, 480, 32, 32, 3, 19}
		invalidate(&bad)
		if _, err := parseStreamFormat(bad); err == nil {
			t.Errorf("accepted case %d with invalid format %+v", i, bad)
		}
	}
}

func TestFormatV2CaptureIdleAndDiscard(t *testing.T) {
	for _, n := range []int{881, 882, 883, 882 * 25} {
		var frames [][]float32
		d, err := newCaptureDSP(streamFormat{44100, 2, 22050, audio.StereoFLFR}, func(pcm []float32) error {
			frames = append(frames, append([]float32(nil), pcm...))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		src := make([]float32, n*2)
		src[len(src)-2] = .5
		if err := d.packet(src, nativeCaptureInfoV2{}); err != nil {
			t.Fatal(err)
		}
		before := len(frames)
		count, err := d.idleTick()
		if err != nil || len(frames) != (n+881)/882 || count != len(frames)-before || audio.IsExactSilence(frames[len(frames)-1]) {
			t.Fatalf("input=%d emitted=%d+%d total=%d err=%v", n, before, count, len(frames), err)
		}
		if count, err := d.idleTick(); err != nil || count != 1 || !audio.IsExactSilence(frames[len(frames)-1]) {
			t.Fatal("repeated idle emitted the tail again")
		}
		if err := d.packet(src[:300], nativeCaptureInfoV2{}); err != nil {
			t.Fatal(err)
		}
		d.discard()
		if d.acc.PendingFrames() != 0 || d.resampler.Position() != (audio.SourcePosition{}) {
			t.Fatal("discard retained capture state")
		}
	}
}

func TestFormatV2CaptureDiscontinuity(t *testing.T) {
	var output []float32
	d, err := newCaptureDSP(streamFormat{48000, 2, 960, audio.StereoFLFR}, func(pcm []float32) error {
		output = append(output, pcm...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	half := make([]float32, audio.FrameFloats/2)
	half[0] = 1.0 / 8388608
	if err := d.packet(half, nativeCaptureInfoV2{}); err != nil {
		t.Fatal(err)
	}
	if err := d.packet(half, nativeCaptureInfoV2{flags: 1, device_position: 960}); err != nil {
		t.Fatal(err)
	}
	if len(output) != audio.FrameFloats || output[0] != half[0] || !audio.IsExactSilence(output[len(half):]) {
		t.Fatal("known gap failed to preserve the first sample and insert silence")
	}
	clear(half)
	if err := d.packet(half, nativeCaptureInfoV2{flags: 5, device_position: 1440}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.idleTick(); err != nil || len(output) != 2*audio.FrameFloats || !audio.IsExactSilence(output[audio.FrameFloats:]) {
		t.Fatal("invalid timestamp on discontinuity retained old PCM")
	}
}

// Use QPC to measure individual 20 ms blocks below the system clock tick.
// Use -benchtime=10000x for a warm 200 seconds of media per direction.
func BenchmarkStereoBlockLatency(b *testing.B) {
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	frequency := kernel.NewProc("QueryPerformanceFrequency")
	counter := kernel.NewProc("QueryPerformanceCounter").Addr()
	var hz int64
	if ok, _, err := frequency.Call(uintptr(unsafe.Pointer(&hz))); ok == 0 || hz <= 0 {
		b.Fatal("QueryPerformanceFrequency:", err)
	}
	for _, tc := range []struct {
		name        string
		fi, fo, ppm int
	}{
		{"192", 44100, 48000, 0}, {"96", 48000, 48000, 500},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r, err := audio.NewSincResampler(audio.ResampleConfig{
				SrcRate: tc.fi, DstRate: tc.fo,
				SrcLayout: audio.StereoFLFR, DstLayout: audio.StereoFLFR,
			})
			if err != nil {
				b.Fatal(err)
			}
			var ticks int64
			now := func() int64 {
				if ok, _, err := syscall.SyscallN(counter, uintptr(unsafe.Pointer(&ticks))); ok == 0 {
					b.Fatal("QueryPerformanceCounter:", err)
				}
				return ticks
			}
			now()
			r.SetDriftPPM(tc.ppm)
			src := make([]float32, tc.fi/50*2)
			dst := make([]float32, (tc.fo/50+16)*2)
			for i := range src {
				src[i] = float32(.8 * math.Sin(.73*float64(i)))
			}
			for range 10 {
				if _, err := r.Process(src, dst); err != nil {
					b.Fatal(err)
				}
			}
			latency := make([]int64, min(b.N, 100000))
			late := 0
			b.ResetTimer()
			for i := range b.N {
				start := now()
				res, err := r.Process(src, dst)
				elapsed := now() - start
				if err != nil || res.AcceptedFrames != len(src)/2 || res.ProducedFrames == 0 {
					b.Fatal(res, err)
				}
				if elapsed > hz/50 {
					late++
				}
				latency[i%len(latency)] = elapsed
			}
			b.StopTimer()
			slices.Sort(latency)
			for _, q := range []struct {
				rank int
				name string
			}{{500, "p50"}, {950, "p95"}, {990, "p99"}, {999, "p99.9"}, {1000, "max"}} {
				i := (len(latency)*q.rank - 1) / 1000
				b.ReportMetric(float64(latency[i])*1e6/float64(hz), q.name+"-us")
			}
			b.ReportMetric(float64(late), "late-blocks")
		})
	}
}
