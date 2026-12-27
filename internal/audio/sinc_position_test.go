package audio

import (
	"math/big"
	"slices"
	"testing"
)

func TestSincPositionLongRun(t *testing.T) {
	// Run every slew step, then batch steady intervals and check the next
	// individual steps. Use arbitrary precision for the independent clock.
	for _, pair := range testDirections {
		fi, fo := pair[0], pair[1]
		for _, ppm := range []int{-5000, -500, -50, 0, 50, 500, 5000} {
			r := testSinc(t, fi, fo, Mono)
			r.SetDriftPPM(ppm)
			n := int64(26*3600*fo + 17)
			var rampSum int64
			target := int64(ppm) * 1000
			for i := 1; i <= fo; i++ {
				r.clock.advance(1)
				limit := int64(i) * 5_000_000 / int64(fo)
				u := max(-limit, min(target, limit))
				if r.clock.current != u {
					t.Fatal("slew rate", pair, ppm, i, r.clock.current, u)
				}
				rampSum += u
			}
			r.clock.advance(uint64(n - int64(fo) - 257))
			for range 257 {
				r.clock.advance(1)
			}
			// t = Fi/Fo * (n + sum(milli-ppm)/1e9)
			total := new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000))
			total.Add(total, big.NewInt(rampSum+(n-int64(fo))*target))
			total.Mul(total, big.NewInt(int64(fi)))
			den := big.NewInt(int64(fo) * 1_000_000_000)
			want := new(big.Rat).SetFrac(total, den)
			pos := r.Position()
			got := new(big.Rat).SetInt64(pos.Frame)
			got.Add(got, new(big.Rat).SetFrac64(int64(pos.Rem), 14_112_000_000_000_000))
			if got.Cmp(want) != 0 || pos.Rem >= phaseDen {
				t.Fatalf("%v %+d ppm got %v want %v", pair, ppm, got, want)
			}
		}
	}
}

func TestSincPositionEdgesAndRestore(t *testing.T) {
	for _, pair := range testDirections {
		r := testSinc(t, pair[0], pair[1], Mono)
		r.SetDriftPPM(-6000)
		if r.clock.target != -5_000_000 {
			t.Fatal("unbounded target")
		}
		src, dst := make([]float32, 2048), make([]float32, 768)
		for i := range src {
			src[i] = float32(i%17) / 17
		}
		edges := make([]SourcePosition, len(dst)+1)
		res, err := r.ProcessWithPositions(src, dst, edges)
		if err != nil || res.ProducedFrames != len(dst) {
			t.Fatal(res, err)
		}
		var scaled int64
		for i, pos := range edges {
			// A separate calculation with one rational division per edge.
			num := scaled * int64(pair[0])
			den := int64(pair[1]) * 1_000_000_000
			want := SourcePosition{Frame: num / den, Rem: uint64(num%den) * (14_112_000 / uint64(pair[1]))}
			if pos != want {
				t.Fatalf("edge %d got %v want %v", i, pos, want)
			}
			scaled += 1_000_000_000 - int64(i+1)*5_000_000/int64(pair[1])
		}
		// The largest legal remainder exercises the final interpolation row.
		pos := SourcePosition{Frame: 4095, Rem: phaseDen - 1}
		if err := RestoreResampler(r, pos, pos.Frame-192, src[:192]); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ProcessWithPositions(src[192:], dst[:1], edges[:2]); err != nil || edges[0] != pos {
			t.Fatal(err, edges[:2])
		}
		// A fractional restart with the retained history must match a
		// continuous conversion starting at that exact source boundary.
		r.Reset()
		_, err = r.ProcessWithPositions(src, dst, edges)
		if err != nil {
			t.Fatal(err)
		}
		replacement := testSinc(t, pair[0], pair[1], Mono)
		p := edges[411]
		if err := RestoreResampler(replacement, p, p.Frame-192, src[p.Frame-192:p.Frame]); err != nil {
			t.Fatal(err)
		}
		tail := make([]float32, len(dst)-411)
		res, err = replacement.Process(src[p.Frame:], tail)
		if err != nil || res.ProducedFrames != len(tail) || !slices.Equal(tail, dst[411:]) {
			t.Fatal("restored history changed tail", pair, p, res, err)
		}
	}
}
