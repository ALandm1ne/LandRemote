package input_test

import (
	"math"
	"testing"
	"time"

	"landremote/internal/input"
)

func TestMotionSourceCadenceAndTail(t *testing.T) {
	if _, err := input.NewMotionSource(60); err == nil {
		t.Fatal("invalid rate")
	}
	for _, hz := range []uint16{500, 1000} {
		s, err := input.NewMotionSource(hz)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		period := time.Second / time.Duration(hz)
		add := func(x int32, us uint32, at time.Duration) {
			t.Helper()
			if _, prior, err := s.Add(x, -x, us, start.Add(at)); err != nil || prior {
				t.Fatal("add")
			}
		}
		add(3, math.MaxUint32-1, 0)
		first, ok, err := s.Tick(start)
		if !ok || err != nil || first.FastSeq != 1 || first.Motion.CumX != 3 {
			t.Fatal("initial sample")
		}
		add(4, 2, period/2)
		if _, ok, _ := s.Tick(start.Add(period - 1)); ok {
			t.Fatal("unbounded F")
		}
		add(5, 3, period)
		last, ok, err := s.Tick(start.Add(period))
		if !ok || err != nil || last.FastSeq != 3 || last.Motion.CumX != 12 || last.NextSegment != 0 {
			t.Fatal("loss of coalesced motion")
		}
		end, ok, err := s.Tick(start.Add(period + 8*time.Millisecond))
		if !ok || err != nil || end.NextSegment != 2 || end.Motion != last.Motion {
			t.Fatal("no idle checkpoint")
		}
		if _, ok, _ := s.Tick(start.Add(time.Hour)); ok {
			t.Fatal("empty idle packet")
		}
		f := newActiveGame(t, unitGain)
		f.queue(t, first)
		f.tick(t)
		f.queue(t, end) // lose the last F
		f.tick(t)
		if got := f.dev.State(); got.X != 12 || got.Y != -12 || f.dev.batches[1][0].X != 9 {
			t.Fatal("lost tail")
		}
		empty, err := s.Fence(gameDown)
		if err != nil || empty.FastSeq != 0 || empty.NextSegment != 3 || empty.Motion.CumX != 0 {
			t.Fatal("empty segment")
		}
	}
}

func TestMotionSourceLimits(t *testing.T) {
	now := time.Now()
	s, _ := input.NewMotionSource(500)
	if _, _, err := s.Add(math.MinInt32, 0, 1, now); err == nil {
		t.Fatal("min int accepted")
	}
	for i := range 513 {
		prior, ok, err := s.Add(1, 0, uint32(i), now)
		if err != nil || ok != (i == 512) || ok && (prior.FastSeq != 512 || prior.NextSegment != 2) {
			t.Fatal("sequence bound", i)
		}
	}
	s.Add(-32766, 0, 0, now)
	if r, ok, err := s.Add(1, 0, 0, now); !ok || err != nil || r.NextSegment != 3 {
		t.Fatal("absolute travel bound")
	}
	for i := range 4 {
		s.Add(-1, 0, 0, now.Add(time.Duration(i+1)*4*time.Millisecond))
	}
	if r, ok, err := s.Tick(now.Add(20 * time.Millisecond)); !ok || err != nil || r.NextSegment != 4 {
		t.Fatal("active checkpoint")
	}
}

func TestGameMotionOrderingAndBounds(t *testing.T) {
	f := newActiveGame(t, unitGain)
	f.queue(t, fast(1, 1, -2, 2), fast(1, 1, -2, 2))
	f.tick(t)
	f.queue(t, fast(1, 3, 2, -2), fast(1, 2, 15, 13))
	f.tick(t)
	if got := f.dev.batches[1][0]; got.X != 4 || got.Y != -4 {
		t.Fatalf("modular residual %+v", got)
	}
	f.queue(t, fast(3, 1, 200, 100), fast(2, 1, 15, 0), fast(2, 2, 25, 0), fast(1, 4, 3, 3),
		fence(1, 5, 5, 5, gameDown))
	f.tick(t)
	if len(f.dev.batches) != 3 || f.dev.batches[2] != ([2]input.Event{{Kind: input.Relative, X: 3, Y: 7}, gameDown}) {
		t.Fatal("fence did not supersede fast motion", f.dev.batches)
	}
	f.tick(t)
	if got := f.dev.State(); got.X != 30 || got.Y != 5 || !got.Buttons[1] {
		t.Fatal("future segment")
	}
	f.queue(t, fence(2, 2, 25, 0, input.Event{Kind: input.Button, Code: 1}), fast(2, 1, 18, 0))
	f.tick(t)
	f.tick(t)
	if got := f.dev.State(); got.X != 30 || !got.Neutral() {
		t.Fatal("late report affected release")
	}

	for name, r := range map[string]input.MouseReport{
		"unmapped":   fence(1, 0, 0, 0, input.Event{Kind: input.Key, Code: 2, Down: true}),
		"absolute":   fence(1, 0, 0, 0, input.Event{Kind: input.Absolute}),
		"wheel":      fence(1, 0, 0, 0, input.Event{Kind: input.Wheel, Y: -1201}),
		"positioned": fence(1, 0, 0, 0, press),
		"phantom_up": fence(1, 0, 0, 0, input.Event{Kind: input.Button, Code: 3}),
		"empty_tail": fence(1, 0, 5, 0, gameDown),
		"gap":        fence(2, 1, 1, 0, gameDown),
		"half_range": fast(1, 1, math.MinInt32, 0),
		"travel":     fast(1, 1, 32767, 1),
		"sequence":   fast(1, 513, 0, 0),
		"overflow":   fence(math.MaxUint32, 1, 1, 1, gameDown),
	} {
		t.Run(name, func(t *testing.T) {
			f := newActiveGame(t, unitGain)
			if f.session.QueueMouse(f.ref, r) == nil && f.session.Tick() == nil {
				t.Fatal("invalid accepted")
			}
			if len(f.dev.batches) != 0 || f.session.Tick() == nil {
				t.Fatal("did not latch")
			}
		})
	}
}

func TestGameMotionGainAndRemainder(t *testing.T) {
	f := newActiveGame(t, input.GameGain{X: 16384, Y: 262144, InvertY: true})
	for i := range 4 {
		f.queue(t, fence(uint32(i+1), 1, -1, -2, input.Event{}))
		f.tick(t)
	}
	if got := f.dev.State(); got.X != -1 || got.Y != 32 {
		t.Fatal("fraction or inversion", got.X, got.Y)
	}
	f.queue(t, fast(5, 1, 20000, 0))
	f.tick(t)
	f.clock.advance(10 * time.Millisecond)
	f.queue(t, fast(5, 2, 0, 0))
	if f.session.Tick() == nil {
		t.Fatal("per-axis travel overflow")
	}
}

func TestGameContradictionCloses(t *testing.T) {
	for _, bad := range []input.MouseReport{
		fast(2, 3, 0, 1), fence(2, 2, 1, 1, input.Event{}), fence(2, 3, 0, 1, input.Event{}), fence(2, 4, 0, 0, gameDown),
	} {
		f := newActiveGame(t, unitGain)
		f.queue(t, fence(1, 0, 0, 0, gameDown))
		f.tick(t)
		f.queue(t, fast(2, 3, 2, 1))
		if f.session.QueueMouse(f.ref, bad) == nil && f.session.Tick() == nil {
			t.Fatal("contradiction", bad)
		}
		if !f.dev.State().Neutral() || len(f.dev.batches) != 1 {
			t.Fatal("missing cleanup")
		}
	}
}

func TestGameDeadlinesAndCapacity(t *testing.T) {
	f := newActiveGame(t, unitGain)
	f.queue(t, fast(2, 1, 15, 0))
	f.clock.advance(30 * time.Millisecond)
	f.queue(t, fast(2, 2, 30, 0))
	f.clock.advance(10 * time.Millisecond)
	f.queue(t, fence(1, 0, 0, 0, backspace))
	f.tick(t)
	f.tick(t)
	if f.dev.State().X != 0 {
		t.Fatal("future replacement extended deadline")
	}
	f.queue(t, fast(2, 3, 13, 0))
	f.tick(t)
	f.clock.advance(60 * time.Millisecond)
	if !f.dev.State().Neutral() || f.session.Tick() == nil {
		t.Fatal("missing reliable tail")
	}

	f = newActiveGame(t, unitGain)
	f.queue(t, fence(1, 0, 0, 0, gameDown))
	f.clock.advance(40 * time.Millisecond)
	if f.session.Tick() == nil || len(f.dev.batches) != 0 {
		t.Fatal("overage edge injected")
	}

	f = newActiveGame(t, unitGain)
	for i := range 64 {
		f.queue(t, fence(uint32(i+1), 0, 0, 0, input.Event{}))
	}
	if f.session.QueueMouse(f.ref, fence(65, 0, 0, 0, backspace)) == nil || f.session.Tick() == nil {
		t.Fatal("unbounded queue")
	}
}

func TestGameTrafficBudget(t *testing.T) {
	for _, tc := range []struct {
		kind  input.GameTraffic
		burst int
		rate  uint16
		size  int
	}{
		{input.GameMouse, 16, 500, 92}, {input.GamePad, 8, 250, 100}, {input.GameFeedback, 4, 100, 60}, {input.GameReliable, 32, 400, 116},
	} {
		var b input.GameBudget
		now := time.Time{}
		take := func() (bool, error) { return b.Admit(now, tc.kind, tc.size, tc.rate) }
		for range tc.burst {
			if ok, err := take(); !ok || err != nil {
				t.Fatal("initial burst")
			}
		}
		if ok, err := take(); ok || (err != nil) != (tc.kind == input.GameReliable) {
			t.Fatal("overflow")
		}
		if tc.kind == input.GameReliable {
			continue
		}
		step := time.Second / time.Duration(tc.rate)
		now = now.Add(step - 1)
		if ok, _ := take(); ok {
			t.Fatal("early refill")
		}
		now = now.Add(1)
		if ok, _ := take(); !ok {
			t.Fatal("fraction lost")
		}
		now = time.Unix(1<<40, 0)
		if ok, _ := take(); !ok {
			t.Fatal("long idle")
		}
	}
	var b input.GameBudget
	now := time.Now()
	for range 64 {
		if b.Reject(now) != nil {
			t.Fatal("early rejection")
		}
	}
	if b.Reject(now) == nil {
		t.Fatal("malformed flood not latched")
	}
}
