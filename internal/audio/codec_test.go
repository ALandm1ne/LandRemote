package audio

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/thesyncim/gopus"
)

func tone(hz float64, sample int) float32 {
	return float32(0.4 * math.Sin(2*math.Pi*hz*float64(sample)/SampleRate))
}

func energy(pcm []float32, ch int, hz float64) float64 {
	var x, y float64
	for i := 0; i < len(pcm)/Channels; i++ {
		s, c := math.Sincos(2 * math.Pi * hz * float64(i) / SampleRate)
		x += c * float64(pcm[i*Channels+ch])
		y += s * float64(pcm[i*Channels+ch])
	}
	return x*x + y*y
}

func newDecoder(t *testing.T) *Decoder {
	t.Helper()
	d, err := NewDecoder()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestOpusStereoRoundTrip(t *testing.T) {
	e, err := NewEncoder(0)
	if err != nil {
		t.Fatal(err)
	}
	d := newDecoder(t)
	if e.Bitrate() != DefaultBitrate {
		t.Fatal(e.Bitrate())
	}
	pcm, decoded := make([]float32, FrameFloats), make([]float32, FrameFloats)
	var packet [MaxPacketBytes]byte
	if _, err := e.Encode(pcm[1:], packet[:]); err == nil {
		t.Fatal("accepted short PCM frame")
	}
	if _, err := d.DecodePLC(decoded[1:]); err == nil {
		t.Fatal("accepted short PLC destination")
	}
	var steady []float32
	for f := 0; f < 12; f++ {
		for i := range FrameSamples {
			pcm[2*i], pcm[2*i+1] = tone(440, f*FrameSamples+i), tone(880, f*FrameSamples+i)
		}
		n, err := e.Encode(pcm, packet[:])
		if err != nil || n <= 0 || n > MaxPacketBytes {
			t.Fatalf("encode %d: %v", n, err)
		}
		n, err = d.Decode(packet[:n], decoded)
		if err != nil || n != FrameSamples {
			t.Fatalf("decode %d: %v", n, err)
		}
		for _, s := range decoded {
			if !(s >= -1 && s <= 1) {
				t.Fatalf("unbounded sample %g", s)
			}
		}
		if f >= 2 {
			steady = append(steady, decoded...)
		}
	}
	for ch, hz := range []float64{440, 880} {
		want, leak := energy(steady, ch, hz), energy(steady, 1-ch, hz)
		if want < 1 || want < 12*leak {
			t.Fatalf("channel %d energy %.1f, leakage %.1f", ch, want, leak)
		}
	}
	if n, err := d.DecodePLC(decoded); err != nil || n != FrameSamples || IsSilent(decoded) {
		t.Fatalf("warm PLC %d: %v", n, err)
	}
	d.Reset()
	if n, err := d.DecodePLC(decoded); err != nil || n != FrameSamples || !IsSilent(decoded) {
		t.Fatalf("cold PLC %d: %v", n, err)
	}
	e.Reset()
	if e.Bitrate() != DefaultBitrate {
		t.Fatal("reset lost bitrate")
	}
}

// Produce a real SILK LBRR carrier. General audio at 128 kb/s can choose
// CELT, so the round-trip music signal alone cannot exercise this path.
func fecPackets(t *testing.T) (before, carrier []byte) {
	t.Helper()
	e, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: SampleRate, Channels: 1, Application: gopus.ApplicationRestrictedSilk})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{e.SetBitrate(24000), e.SetBandwidth(gopus.BandwidthWideband), e.SetPacketLoss(20)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	e.SetFEC(true)
	var pcm [FrameSamples]float32
	var packet [MaxPacketBytes]byte
	var previous, twoBack []byte
	for f := 0; f < 40; f++ {
		for i := range pcm {
			pcm[i] = tone(220, f*FrameSamples+i) + 0.35*tone(440, f*FrameSamples+i)
		}
		n, err := e.Encode(pcm[:], packet[:])
		if err != nil {
			t.Fatal(err)
		}
		if f >= 4 && gopus.PacketHasLBRR(packet[:n]) {
			return twoBack, bytes.Clone(packet[:n])
		}
		twoBack, previous = previous, bytes.Clone(packet[:n])
	}
	t.Fatal("encoder produced no LBRR carrier")
	return nil, nil
}

func TestFECAndFallback(t *testing.T) {
	before, carrier := fecPackets(t)
	a, b := newDecoder(t), newDecoder(t)
	x, y := make([]float32, FrameFloats), make([]float32, FrameFloats)
	for _, d := range []*Decoder{a, b} {
		if _, err := d.Decode(before, x); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := a.DecodeFEC(carrier, x); err != nil || n != FrameSamples {
		t.Fatalf("FEC %d: %v", n, err)
	}
	if _, err := b.DecodePLC(y); err != nil {
		t.Fatal(err)
	}
	if slices.Equal(x, y) || IsSilent(x) {
		t.Fatal("LBRR recovery produced PLC or silence")
	}
	if n, err := a.Decode(carrier, x); err != nil || n != FrameSamples {
		t.Fatalf("following primary %d: %v", n, err)
	}
	a.Reset()
	b.Reset()
	for _, d := range []*Decoder{a, b} {
		if _, err := d.Decode(before, x); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.DecodeFEC([]byte{0xf8, 0xff, 0xfe}, x); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DecodePLC(y); err != nil || !slices.Equal(x, y) {
		t.Fatalf("missing LBRR did not fall back to PLC: %v", err)
	}
}

func TestEncoderLiveBitrate(t *testing.T) {
	e, err := NewEncoder(0)
	if err != nil {
		t.Fatal(err)
	}
	d := newDecoder(t)
	pcm := make([]float32, FrameFloats)
	for i := range pcm {
		pcm[i] = tone(500, i/Channels)
	}
	var packet [MaxPacketBytes]byte
	for _, bps := range []int{32000, 96000, 256000, 320000, 510000} {
		if err := e.SetBitrate(bps); err != nil || e.Bitrate() != bps {
			t.Fatal(bps, e.Bitrate(), err)
		}
		for _, bad := range []int{-1, 0, 31999, 510001} {
			if e.SetBitrate(bad) == nil || e.Bitrate() != bps {
				t.Fatal("invalid update", bad)
			}
		}
		n, err := e.Encode(pcm, packet[:])
		if err != nil || n == 0 {
			t.Fatal(n, err)
		}
		if n, err := d.Decode(packet[:n], make([]float32, FrameFloats)); err != nil || n != FrameSamples {
			t.Fatal(n, err)
		}
	}
}
