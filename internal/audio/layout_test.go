package audio

import (
	"math"
	"slices"
	"testing"
)

func TestLayoutMasks(t *testing.T) {
	for _, tc := range []struct {
		channels   int
		mask       uint32
		extensible bool
		want       ChannelLayout
	}{
		{1, 0, false, Mono}, {2, 0, false, StereoFLFR},
		{1, 4, true, Mono}, {2, 3, true, StereoFLFR},
		{6, 0x3f, true, Surround51Back}, {6, 0x60f, true, Surround51Side}, {8, 0x63f, true, Surround71},
		{2, 0, true, Unknown}, {2, 5, true, Unknown}, {1, 3, true, Unknown}, {6, 0x63f, true, Unknown},
		{6, 0, false, Unknown}, {8, 0x00ff, true, Unknown}, {0, 0, false, Unknown}, {9, 0x1ff, true, Unknown},
	} {
		got, err := NormalizeLayout(tc.channels, tc.mask, tc.extensible)
		if got != tc.want || (err == nil) != (got != Unknown) || err == nil && got.Channels() != tc.channels {
			t.Errorf("%+v got %v %v", tc, got, err)
		}
	}
	const w = .70710678
	for _, layout := range []ChannelLayout{Surround51Back, Surround51Side, Surround71} {
		r, err := NewSincResampler(ResampleConfig{48000, 48000, layout, StereoFLFR})
		if err != nil {
			t.Fatal(err)
		}
		n := layout.Channels()
		div := 1 + float64(n/2-1)*w
		for ch := range n {
			r.Reset()
			pcm := make([]float32, n*256)
			for i := range 256 {
				pcm[i*n+ch] = 1
			}
			dst := make([]float32, 512)
			res, err := r.Process(pcm, dst)
			if err != nil || res.ProducedFrames <= 128 {
				t.Fatal(res, err)
			}
			left := [8]float64{1, 0, w, 0, w, 0, w, 0}
			right := [8]float64{0, 1, w, 0, 0, w, 0, w}
			if math.Abs(float64(dst[256])-left[ch]/div) > 2e-6 || math.Abs(float64(dst[257])-right[ch]/div) > 2e-6 {
				t.Errorf("layout %d speaker %d: %v", layout, ch, dst[256:258])
			}
		}
	}
	for _, tc := range []struct {
		layout   ChannelLayout
		in, want []float32
	}{
		{Mono, []float32{.5}, []float32{.5, .5}},
		{StereoFLFR, []float32{1, -.5}, []float32{.25}},
		{StereoFLFR, []float32{1, -.5}, []float32{1, -.5, 0, 0, 0, 0, 0, 0}},
	} {
		got := slices.Repeat([]float32{42}, len(tc.want))
		convertFrame(tc.in, got, tc.layout)
		if !slices.Equal(got, tc.want) {
			t.Error(tc.in, got)
		}
	}
}

func TestLayoutSanitizeBeforeMix(t *testing.T) {
	r, err := NewSincResampler(ResampleConfig{48000, 48000, Surround51Side, StereoFLFR})
	if err != nil {
		t.Fatal(err)
	}
	src := make([]float32, 6*100)
	src[0], src[1], src[2], src[3] = 2, float32(math.Inf(1)), float32(math.NaN()), float32(math.Inf(-1))
	var dst [100]float32
	if _, err := r.Process(src, dst[:]); err != nil {
		t.Fatal(err)
	}
	if r.Stats().NonFinite != 3 || r.Stats().InputOverload != 1 || dst[0] <= 0 || dst[1] != 0 {
		t.Fatal(r.Stats(), dst[:2])
	}
	if IsExactSilence([]float32{1.0 / (1 << 23)}) || IsExactSilence([]float32{-1.0 / (1 << 23)}) || !IsExactSilence([]float32{0, math.Float32frombits(1 << 31)}) {
		t.Fatal("LSB lost")
	}
}
