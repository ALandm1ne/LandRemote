package media

import "testing"

func TestClock90kWrapAndReorder(t *testing.T) {
	var c Clock90k
	const wrap = 1 << 32
	for _, test := range []struct {
		raw uint32
		pts uint64
	}{
		{wrap - 30, wrap - 30}, {wrap - 1, wrap - 1}, {0, wrap}, {0, wrap},
		{17, wrap + 17}, {wrap - 2, wrap + 17}, {19, wrap + 19},
		{1 << 31, wrap + 1<<31}, {wrap - 1, wrap*2 - 1}, {9, wrap*2 + 9},
	} {
		if got := c.Unwrap(test.raw); got != test.pts {
			t.Fatalf("unwrap(%d)=%d, want %d", test.raw, got, test.pts)
		}
	}
	c.Reset()
	if c.Unwrap(0) != 0 || c.Unwrap(1<<31) != 0 || c.Unwrap(3000) != 3000 {
		t.Fatal("reset or half-range ambiguity")
	}
}

func TestAUIdentityAndCaps(t *testing.T) {
	c := DecodeCaps{Codecs: map[string]CodecCaps{"h264": {NV12: true}}}
	copy := c.Clone()
	delete(copy.Codecs, "h264")
	if !c.Codecs["h264"].NV12 {
		t.Fatal("shared caps map")
	}
	for i := 0; i < 8; i++ {
		id := AUIdentity{Epoch: uint64(i & 1), ConfigID: uint32(i & 2), Seq: uint64(i & 4)}
		if id.Valid() != (i == 7) {
			t.Fatal(id)
		}
	}
}
