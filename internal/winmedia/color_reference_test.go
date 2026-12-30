package winmedia

import (
	"math"
	"testing"
)

// Double precision reference independent of the HLSL kernels.
func pqReference(nits float64) float64 {
	p := math.Pow(nits/10000, 2610.0/16384)
	return math.Pow((3424+2413*32*p)/(4096+2392*32*p), 2523.0/32)
}

func shoulderReference(white float64) float64 {
	lo, hi := 0., 128.
	for range 64 {
		a := (lo + hi) / 2
		if math.Log1p(a*(10000/white-.6)) > .4*a {
			lo = a
		} else {
			hi = a
		}
	}
	return hi
}

func toneReference(nits, white, a float64) int {
	y := min(10000, max(0, nits)) / white
	if y > .6 {
		y = .6 + math.Log1p(a*(y-.6))/a
	}
	if y < .018 {
		y *= 4.5
	} else {
		y = 1.099*math.Pow(y, .45) - .099
	}
	return int(math.Round(16 + 219*y))
}

func TestColorReference(t *testing.T) {
	nits := [...]float64{0, 80, 100, 160, 203, 400, 1000, 4000, 10000}
	y10 := [...]int{64, 490, 509, 551, 573, 636, 723, 855, 940}
	for i, n := range nits {
		if y := int(math.Round(64 + 876*pqReference(n))); y != y10[i] {
			t.Errorf("%g nit: Y10=%d", n, y)
		}
	}
	for _, test := range []struct {
		white, a float64
		y8       [9]int
	}{
		{80, 19.4837369772, [9]int{16, 201, 204, 208, 210, 216, 222, 230, 235}},
		{160, 17.4668775698, [9]int{16, 171, 189, 202, 205, 212, 220, 229, 235}},
		{203, 16.7632316766, [9]int{16, 153, 169, 197, 202, 211, 219, 229, 235}},
	} {
		a := shoulderReference(test.white)
		if math.Abs(a-test.a) > 1e-9 {
			t.Fatal(test.white, a)
		}
		for i, n := range nits {
			if got := toneReference(n, test.white, a); got != test.y8[i] {
				t.Errorf("%g nit, white=%g Y8=%d", n, test.white, got)
			}
		}
	}
}
