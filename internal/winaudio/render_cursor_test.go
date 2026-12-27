package winaudio

import (
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/audio"
)

func cursorConfig(rate int) audio.ResampleConfig {
	return audio.ResampleConfig{SrcRate: audio.SampleRate, DstRate: rate, SrcLayout: audio.StereoFLFR, DstLayout: audio.StereoFLFR}
}

func TestCursorPartialAgainSwitch(t *testing.T) {
	var c renderCursor
	cfg := cursorConfig(44100)
	if err := c.Rebuild(cfg); err != nil {
		t.Fatal(err)
	}
	var input [audio.FrameFloats]float32
	for i := range input {
		input[i] = float32(.5 * math.Sin(float64(i)*.05))
	}
	for block := range 5 {
		if err := c.accept(input[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := c.produce(500, 7, 11, 13); err != nil {
			t.Fatal(err)
		}
		b := &c.Pending
		if b.Positions[0] != c.Committed || b.remaining() == 0 || b.Positions[b.remaining()] != c.Produced {
			t.Fatal("edges")
		}
		for edge := range b.Positions {
			prev := c.Committed
			for _, tags := range [][3]uint64{{8, 11, 13}, {7, 12, 13}, {7, 11, 14}} {
				if err := c.Commit(1, tags[0], tags[1], tags[2]); !errors.Is(err, ErrStaleAuthorization) || c.Committed != prev {
					t.Fatal("stale commit", edge)
				}
			}
			// errAgain leaves the cursor unchanged until a successful write.
			if edge != 0 {
				if err := c.Commit(1, 7, 11, 13); err != nil {
					t.Fatal(err)
				}
			}
			if c.Committed != b.Positions[edge] || b.Written != edge || c.Committed.Frame < prev.Frame {
				t.Fatal("partial commit", edge)
			}
			if err := c.Rebuild(cfg); err != nil || b.Written != edge || b.remaining() != len(b.Positions)-edge-1 {
				t.Fatal("same format", edge, err)
			}
			if block == 4 && edge == 317 {
				break
			}
		}
	}
	pos, accepted, allocated := c.Committed, c.Accepted, c.allocated
	if pos.Rem == 0 || pos == c.Produced {
		t.Fatal("test needs a fractional partial commit")
	}
	if err := c.Rebuild(cursorConfig(96000)); err != nil {
		t.Fatal(err)
	}
	if c.Produced != pos || c.Accepted != accepted || c.Pending.remaining() != 0 {
		t.Fatal("lost rollback position")
	}
	charged, err := c.produce(500, 7, 11, 13)
	b := &c.Pending
	if err != nil || b.remaining() == 0 || b.Positions[0] != pos || c.Accepted != accepted || int64(charged) != max(0, c.Produced.Frame-allocated) {
		t.Fatal("rollback double charged or skipped source", err, charged, c.Produced, allocated)
	}
	// No zero-history restart: compare the first reconstructed sample to the
	// sine at the committed fractional source time.
	x := float64(pos.Frame-4*audio.FrameSamples) + float64(pos.Rem)/14_112_000_000_000_000
	if math.Abs(.5*math.Sin(.1*x)-float64(b.PCM[0])) > 1e-5 {
		t.Fatal("wrong source history", x, b.PCM[0])
	}
	if err := c.Commit(b.remaining()+1, 7, 11, 13); err == nil || c.Committed != pos {
		t.Fatal("overcommit")
	}
	src, pcm, edges := c.SourceRing, b.PCM, b.Positions
	c.Discard()
	if c.Accepted != 0 || c.filter != nil || c.Pending.remaining() != 0 ||
		slices.ContainsFunc(src, func(x float32) bool { return x != 0 }) ||
		slices.ContainsFunc(pcm, func(x float32) bool { return x != 0 }) ||
		slices.ContainsFunc(edges, func(x audio.SourcePosition) bool { return x != (audio.SourcePosition{}) }) {
		t.Fatal("source, FIR or pending tail survived discard")
	}
}

func TestSwitchReusesOnlyUnwrittenTail(t *testing.T) {
	for _, rate := range []int{48000, 44100, 96000} {
		var old, next mockOutput
		var pulls atomic.Int32
		var once sync.Once
		ready := make(chan struct{})
		c := &mockControl{}
		c.lookup = func(string) (string, error) {
			if c.seq.Load() != 0 {
				return "replacement", nil
			}
			return "default", nil
		}
		c.open = func(id string) (*renderDevice, error) {
			if old.control == nil {
				return old.device(id, 48000, 2, 480), nil
			}
			return next.device(id, rate, 2, 960), nil
		}
		c.hook = func(point string) {
			if point != "release" {
				return
			}
			if old.closed == 0 {
				if rate == 96000 {
					// A notification-driven switch includes default-route debounce.
					c.seq.Add(1)
				} else {
					old.paddingErr = errChanged
				}
			} else {
				once.Do(func() { close(ready) })
			}
		}
		s, err := startRender(t.Context(), RoutedRenderOptions{Initial: RouteIntent{Seq: 1}}, nil, func(dst []float32) bool {
			id := pulls.Add(1)
			for i := range dst {
				dst[i] = float32(id)*.1 + float32(i/2)*.0001
			}
			return true
		}, c.create)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			_ = s.Close()
			t.Fatal("reopen timeout", rate)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if len(old.samples) != 960 || len(next.samples) == 0 || math.Abs(float64(next.samples[0])-.148) > .00001 {
			t.Fatalf("rate %d, old frames %d, new prefix %v, pulls %d", rate, len(old.samples)/2, next.samples[:min(4, len(next.samples))], pulls.Load())
		}
	}
}
