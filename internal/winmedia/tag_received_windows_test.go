//go:build windows && cgo

package winmedia

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeadlessTagReceived(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := errors.New("fixture complete")
	log := func(s string) { t.Log(s) }
	// Feed a finite pattern stream, with only the second and fourth AUs tagged.
	// Leave extra untagged AUs for decoders that buffer their output.
	samples := make(chan Sample, 16)
	tag := func(i int) FrameTag { return FrameTag{Epoch: 1, Serial: uint64(i + 1), Proof: [16]byte{1}} }
	err := SourceWithControl(ctx, "pattern", new(atomic.Bool), func(s Sample) error {
		samples <- s
		if len(samples) == cap(samples) {
			return done
		}
		return nil
	}, log, SourceControl{Issue: func() (FrameTag, bool) {
		i := len(samples)
		return tag(i), i == 1 || i == 3
	}})
	if err != done {
		t.Fatalf("pattern source: %v", err)
	}

	var received, matched int
	err = SinkWithControl(ctx, false, samples, SinkControl{Mode: ViewerControlSim,
		TagReceived: func() { received++ },
		Frame: func(pixels []byte, shown bool, got FrameTag, tagged bool) error {
			i, ok := ReadCounter(pixels)
			if !ok || shown {
				t.Fatal("expected synthetic pixels without presentation")
			}
			if tagged != (i == 1 || i == 3) || (tagged && got != tag(int(i))) {
				t.Fatalf("wrong receipt for pattern frame %d", i)
			}
			if tagged {
				matched++
			}
			if i >= 4 && matched == 2 {
				return done
			}
			return nil
		},
	}, log)
	if err != done || received != 2 || matched != 2 {
		t.Fatalf("sink: %v; received=%d matched=%d, want two of each", err, received, matched)
	}
}
