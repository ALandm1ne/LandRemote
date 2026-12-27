package audio

import (
	"errors"
	"math"
	"sync"
)

const (
	sincPhases    = 512
	maxTaps       = 192
	maxTables     = 8
	maxTableBytes = 4 << 20
)

type filterKey struct {
	src, dst, taps, phases int
	beta, cutoff           float64
}

// Center the transition between 20 kHz and the lower Nyquist limit,
// reserving the full positive clock correction on downsampling paths.
// The cutoff is in cycles per input frame, independently for each direction.
func filterFor(src, dst int) (filterKey, bool) {
	var taps int
	switch [2]int{src, dst} {
	case [2]int{44100, 48000}, [2]int{48000, 44100}, [2]int{96000, 48000}:
		taps = 192
	case [2]int{48000, 96000}, [2]int{48000, 48000}:
		taps = 96
	default:
		return filterKey{}, false
	}
	stop := .5 * min(float64(src), float64(dst)/1.005)
	return filterKey{src, dst, taps, sincPhases, 11, (20000 + stop) / (2 * float64(src))}, true
}

type sincTable struct {
	key   filterKey
	coeff []float32
}

// The five supported keys fit permanently. Serial preparation bounds both
// scratch space and CPU. Published rows are immutable and never evicted.
type tableCache struct {
	mu           sync.Mutex
	tables       [maxTables]*sincTable
	count, bytes int
}

var sharedTables tableCache

func (c *tableCache) get(key filterKey) (*sincTable, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, table := range c.tables[:c.count] {
		if table.key == key {
			return table, nil
		}
	}
	size := (key.phases + 1) * key.taps * 4
	if c.count == maxTables || size > maxTableBytes-c.bytes {
		return nil, errors.New("audio: sinc coefficient cache full")
	}
	t := buildSincTable(key)
	c.tables[c.count] = t
	c.count++
	c.bytes += size
	return t, nil
}

// I0(x) = sum((x/2)^(2k)/(k!)^2). Only used when preparing tables.
func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1.0; ; k++ {
		term *= x * x / (4 * k * k)
		sum += term
		if term < sum*1e-17 {
			return sum
		}
	}
}

func buildSincTable(key filterKey) *sincTable {
	coeff := make([]float32, key.taps*(key.phases+1))
	m, i0 := key.taps/2, besselI0(key.beta)
	var row [maxTaps]float64
	for p := 0; p <= key.phases; p++ {
		mu := float64(p) / float64(key.phases)
		sum := 0.0
		for i := range key.taps {
			x := float64(i+1-m) - mu
			u := x / float64(m)
			window := besselI0(key.beta*math.Sqrt(max(0, 1-u*u))) / i0
			h := 2 * key.cutoff
			if x != 0 {
				h = math.Sin(math.Pi*h*x) / (math.Pi * x)
			}
			row[i] = h * window
			sum += row[i]
		}
		for i := range key.taps {
			coeff[p*key.taps+i] = float32(row[i] / sum)
		}
	}
	return &sincTable{key, coeff}
}
