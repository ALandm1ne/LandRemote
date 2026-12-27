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
		var r Resampler = NewLinearResampler(48000, 2, 96000, channels)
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
