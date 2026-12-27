package input

import (
	"math"
	"testing"
)

func TestMapPixelIndexEndpoints(t *testing.T) {
	for _, tc := range [][3]int32{{-1, 2, 3}, {2, 2, 3}, {0, 0, 1}, {0, 1, 0}, {0, -1, 1}, {0, 1, -1}} {
		if v, ok := MapPixelIndex(tc[0], tc[1], tc[2]); ok || v != 0 {
			t.Fatal(tc, v, ok)
		}
	}
	for _, src := range []int32{1, 2, 3, 8, 99, 1921, 4096, math.MaxInt32} {
		for _, dst := range []int32{1, 2, 5, 64, 100, 1080, 3841, math.MaxInt32} {
			last := int32(-1)
			for i := int32(0); ; {
				v, ok := MapPixelIndex(i, src, dst)
				if !ok || v < last || v >= dst || (i == 0 && v != 0) || (src > 1 && i == src-1 && v != dst-1) {
					t.Fatalf("%d/%d -> %d/%d (previous %d)", i, src, v, dst, last)
				}
				if src > 1 {
					mirror, _ := MapPixelIndex(src-1-i, src, dst)
					// Both complementary halves round up on an exact tie.
					want := dst - 1
					if (2*int64(i)*int64(dst-1))%(2*int64(src-1)) == int64(src-1) {
						want++
					}
					if v+mirror != want {
						t.Fatalf("symmetry at %d/%d -> %d: %d + %d", i, src, dst, v, mirror)
					}
				}
				if i == src-1 {
					break
				}
				last = v
				i = min(src-1, i+1)
				if src == math.MaxInt32 && i == 2048 {
					i = src - 2048
				}
			}
		}
	}
}
