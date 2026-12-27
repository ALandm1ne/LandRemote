package audio

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
)

func TestStreamingResampler(t *testing.T) {
	for _, rates := range [][2]int{{44100, 48000}, {96000, 48000}, {48000, 44100}, {48000, 48000}, {48000, 8000}, {48000, 16000}, {48000, 96000}} {
		t.Run(fmt.Sprintf("%d-to-%d", rates[0], rates[1]), func(t *testing.T) {
			// Include the right endpoint so the exact 100 ms output is known.
			n := rates[0] / 10
			pcm := make([]float32, (n+1)*2)
			for i := 0; i <= n; i++ {
				pcm[2*i] = float32(i) / float32(n)
				pcm[2*i+1] = -pcm[2*i]
			}
			r := NewLinearResampler(rates[0], 2, rates[1], 2)
			whole := r.Process(pcm, nil)
			if want := (rates[1]/10 + 1) * 2; len(whole) != want {
				t.Fatalf("length %d want %d", len(whole), want)
			}
			for i := 0; i < len(whole)/2; i++ {
				want := float64(i) / float64(rates[1]/10)
				if math.Abs(float64(whole[2*i])-want) > 1e-6 || whole[2*i+1] != -whole[2*i] {
					t.Fatalf("ramp at %d", i)
				}
			}
			r.Reset()
			var chunks, scratch []float32
			for len(pcm) > 0 {
				k := min(74, len(pcm))
				scratch = r.Process(pcm[:k], scratch)
				chunks = append(chunks, scratch...)
				pcm = pcm[k:]
			}
			if !slices.Equal(chunks, whole) {
				t.Fatal("chunk boundary changed samples")
			}
		})
	}
}

func TestResamplerResetDiscardsHistory(t *testing.T) {
	for _, channels := range []int{1, 2, 6, 8} {
		r := NewLinearResampler(48000, 2, 96000, channels)
		r.SetDriftPPM(-500)
		scratch := r.Process([]float32{1, .5, 1, .5}, nil)
		r.Reset()
		r.SetDriftPPM(0)
		got := r.Process([]float32{0, 0, 0, 0}, scratch)
		if len(got) != 3*channels || !IsSilent(got) {
			t.Fatalf("%d channels retained old interpolation history: %v", channels, got)
		}
	}
}

func TestResamplerSelectionAndLinearAdapter(t *testing.T) {
	for _, pair := range testDirections {
		r, err := NewResampler(ResampleConfig{pair[0], pair[1], StereoFLFR, StereoFLFR})
		if _, ok := r.(*SincResampler); !ok || err != nil {
			t.Fatal(pair, err)
		}
	}
	for _, pair := range [][2]int{{8000, 48000}, {16000, 48000}, {48000, 24000}, {48000, 32000}, {48000, 88200}} {
		cfg := ResampleConfig{pair[0], pair[1], StereoFLFR, StereoFLFR}
		if _, err := NewSincResampler(cfg); err == nil {
			t.Fatal("uncalibrated direction", pair)
		}
		r, err := NewResampler(cfg)
		if _, ok := r.(*linearAdapter); !ok || err != nil {
			t.Fatal(pair, err)
		}
		const frames = 240
		src := make([]float32, 2*frames)
		for i := range src {
			src[i] = float32(i) / float32(len(src))
		}
		want := NewLinearResampler(pair[0], 2, pair[1], 2).Process(src, nil)
		var dst [2]float32
		var edges [2]SourcePosition
		var got []float32
		for {
			start := r.Position()
			res, err := r.ProcessWithPositions(src, dst[:], edges[:])
			if err != nil || edges[0] != start || edges[res.ProducedFrames] != r.Position() {
				t.Fatal(res, err)
			}
			src = src[2*res.AcceptedFrames:]
			got = append(got, dst[:res.ProducedFrames*2]...)
			if res.NeedInputFrames > 0 {
				break
			}
		}
		if !slices.Equal(want, got) {
			t.Fatalf("legacy stream changed %v lengths %d/%d", pair, len(want), len(got))
		}
		for {
			res, err := r.Flush(dst[:])
			if err != nil {
				t.Fatal(err)
			}
			if res.ProducedFrames == 0 {
				break
			}
			got = append(got, dst[:]...)
		}
		if len(got)/2 != (frames*pair[1]+pair[0]-1)/pair[0] {
			t.Fatal("tail", pair, len(got))
		}
	}
}

func TestRemix(t *testing.T) {
	for _, tc := range []struct{ src, dst []float32 }{
		{[]float32{.25}, []float32{.25, .25}},
		{[]float32{1, -.5}, []float32{.25}},
		{[]float32{1, -.5}, []float32{1, -.5, 0, 0, 0, 0}},
		{[]float32{.9, 0, .5, 1, 1, 1}, []float32{1, .35355}},
		{[]float32{.25, -.5, 1, 1}, []float32{.25, -.5}},
	} {
		r := NewLinearResampler(48000, len(tc.src), 48000, len(tc.dst))
		got := r.Process(tc.src, make([]float32, 0, len(tc.dst)))
		if !slices.Equal(got, tc.dst) {
			t.Errorf("remix %v -> %v want %v", tc.src, got, tc.dst)
		}
	}
}

func TestLinearAdapterBoundedEdges(t *testing.T) {
	r, err := NewResampler(ResampleConfig{48000, 8000, StereoFLFR, Mono})
	if err != nil {
		t.Fatal(err)
	}
	r.SetDriftPPM(5000)
	var src [2]float32
	var dst [1]float32
	var edges [2]SourcePosition
	for i := int64(1); i <= 400; i++ {
		res, err := r.ProcessWithPositions(src[:], dst[:], edges[:])
		if err != nil || res.AcceptedFrames != 1 || r.Position().Frame > i {
			t.Fatalf("linear rollback exceeded accepted input %d: %v %v", i, r.Position(), err)
		}
	}
}

func TestAccumulatorAndSilence(t *testing.T) {
	var a FrameAccumulator
	pcm := make([]float32, FrameFloats*3+75)
	for i := range pcm {
		pcm[i] = float32(i)
	}
	var got []float32
	emit := func(frame []float32) error {
		if len(frame) != FrameFloats {
			t.Fatal(len(frame))
		}
		got = append(got, frame...)
		return nil
	}
	if err := a.Push(pcm[:137], emit); err != nil {
		t.Fatal(err)
	}
	if err := a.Push(pcm[137:], emit); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, pcm[:FrameFloats*3]) {
		t.Fatal("accumulator lost data")
	}
	a.Reset()
	stop := errors.New("stop")
	callback := func([]float32) error { return stop }
	if err := a.Push(pcm[:FrameFloats-1], callback); err != nil {
		t.Fatal("stale data after reset")
	}
	if err := a.Push(pcm[:1], callback); err != stop {
		t.Fatal("lost callback error")
	}
	if !IsSilent([]float32{0, -1e-6, 1e-6}) || IsSilent([]float32{1.01e-6}) || IsSilent([]float32{float32(math.NaN())}) {
		t.Fatal("silence threshold")
	}
}

func TestAccumulatorPadsRealTailOnce(t *testing.T) {
	var a FrameAccumulator
	pcm := []float32{.25, -.75}
	err := a.Push(pcm, func([]float32) error { t.Fatal("partial frame"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := a.PadSilence(func(frame []float32) error {
		if !slices.Equal(frame[:2], pcm) || !IsSilent(frame[2:]) {
			t.Fatal("tail discarded or repeated")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.PadSilence(func(frame []float32) error {
		if len(frame) != FrameFloats || !IsSilent(frame) {
			t.Fatal("idle frame carried previous samples")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNewFrameAccumulator(t *testing.T) {
	for _, n := range []int{-1, 0, 80, 159, 161, 320, 479, 481, 959, 961, 1920} {
		if a, err := NewFrameAccumulator(n); a != nil || err == nil {
			t.Fatalf("accepted %d samples", n)
		}
	}
	for _, n := range []int{160, 480, 960} {
		a, err := NewFrameAccumulator(n)
		if err != nil {
			t.Fatal(err)
		}
		width := n * Channels
		src := make([]float32, width*2+2)
		for i := range src {
			src[i] = float32(i + 1)
		}
		var dst []float32
		emit := func(frame []float32) error {
			if len(frame) != width || cap(frame) != width {
				t.Fatal(n, len(frame), cap(frame))
			}
			dst = append(dst, frame...)
			return nil
		}
		if err := a.Push(src[:3], emit); err != nil {
			t.Fatal(err)
		}
		if err := a.Push(src[3:], emit); err != nil || a.PendingFrames() != 1 {
			t.Fatal(n, err, a.PendingFrames())
		}
		if err := a.PadSilence(emit); err != nil || len(dst) != width*3 ||
			!slices.Equal(dst[:len(src)], src) || !IsExactSilence(dst[len(src):]) {
			t.Fatal("bad padded frame", n, err)
		}
		a.Reset()
		if err := a.PadSilence(emit); err != nil || !IsExactSilence(dst[width*3:]) {
			t.Fatal("reset discarded size or retained PCM", n, err)
		}
	}
}
