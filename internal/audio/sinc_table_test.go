package audio

import (
	"math"
	"sync"
	"testing"
)

var testDirections = [][2]int{{44100, 48000}, {48000, 44100}, {96000, 48000}, {48000, 96000}, {48000, 48000}}

func testSinc(t testing.TB, fi, fo int, layout ChannelLayout) *SincResampler {
	t.Helper()
	r, err := NewSincResampler(ResampleConfig{fi, fo, layout, layout})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSincNormalizedRows(t *testing.T) {
	for _, pair := range testDirections {
		table := testSinc(t, pair[0], pair[1], StereoFLFR).table
		n := table.key.taps
		if len(table.coeff) != 513*n || table.key.cutoff > .5*min(1, float64(pair[1])/float64(pair[0])) {
			t.Fatal("table geometry", table.key)
		}
		var worst float64
		for p := 0; p <= 512; p++ {
			sum := 0.0
			for i, c := range table.coeff[p*n : (p+1)*n] {
				if math.Abs(float64(c-table.coeff[(513-p)*n-1-i])) > 1e-7 {
					t.Fatalf("phase symmetry %v %d %d", pair, p, i)
				}
				sum += float64(c)
			}
			worst = max(worst, math.Abs(sum-1))
		}
		t.Logf("%v taps=%d beta=%.1f cutoff=%.9f worst DC error %.5g", pair, n, table.key.beta, table.key.cutoff, worst)
		if !(worst <= 2e-6) {
			t.Fatal("DC normalization", pair, worst)
		}
	}
}

func TestSincCacheBudget(t *testing.T) {
	var c tableCache
	var wg sync.WaitGroup
	var refs [20]*sincTable
	for i := range refs {
		wg.Go(func() {
			pair := testDirections[i%len(testDirections)]
			key, _ := filterFor(pair[0], pair[1])
			table, err := c.get(key)
			if err != nil {
				t.Error(err)
			}
			refs[i] = table
		})
	}
	wg.Wait()
	for i, ref := range refs {
		if ref != refs[i%len(testDirections)] || ref == nil {
			t.Fatal("duplicate construction")
		}
	}
	if c.count != 5 || c.bytes != 3*393984+2*196992 {
		t.Fatal(c.count, c.bytes)
	}
	key := refs[0].key
	for range 3 {
		key.beta -= .1
		if _, err := c.get(key); err != nil {
			t.Fatal(err)
		}
	}
	key.beta -= .1
	if _, err := c.get(key); err == nil || c.count > 8 || c.bytes > 4<<20 {
		t.Fatal("cache over budget")
	}
	if table, err := c.get(refs[0].key); err != nil || table != refs[0] {
		t.Fatal("referenced table evicted")
	}
	full := tableCache{bytes: 4 << 20}
	if _, err := full.get(key); err == nil {
		t.Fatal("cache byte limit ignored")
	}
}
