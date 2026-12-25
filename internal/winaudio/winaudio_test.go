package winaudio

import (
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"landremote/internal/audio"
)

func TestBuildAvailability(t *testing.T) {
	if runtime.GOOS != "windows" && Available {
		t.Fatal("native audio outside Windows")
	}
	info, _ := debug.ReadBuildInfo()
	for _, setting := range info.Settings {
		if setting.Key == "CGO_ENABLED" && Available != (runtime.GOOS == "windows" && setting.Value == "1") {
			t.Fatal("wrong build availability")
		}
	}
	ctx := context.Background()
	_, captureErr := (CaptureConfig{}).Run(ctx)
	sink, renderErr := (RenderConfig{}).Open(ctx)
	if captureErr == nil || renderErr == nil || sink != nil {
		t.Fatal("unexpected success with nil callbacks")
	}
	if errors.Is(captureErr, ErrUnavailable) == Available || errors.Is(renderErr, ErrUnavailable) == Available {
		t.Fatal("wrong availability errors")
	}
}

func TestMutedPullKeepsCadence(t *testing.T) {
	var s RenderSink
	var frame [audio.FrameFloats]float32
	calls := 0
	pull := func(dst []float32) bool { calls++; dst[0] = .5; return true }
	s.SetMuted(true)
	for range 3 {
		if !s.pull(frame[:], pull) || !audio.IsSilent(frame[:]) {
			t.Fatal("muted frame contains signal")
		}
	}
	s.SetMuted(false)
	if s.Muted() || s.pull(frame[:], pull) || frame[0] != .5 {
		t.Fatal("unmute lost frame")
	}
	if !s.pull(frame[:], func([]float32) bool { return false }) || !audio.IsSilent(frame[:]) {
		t.Fatal("underrun repeated old PCM")
	}
	if calls != 4 || s.Stats() != (RenderStats{FramesPulled: 5, SilentFrames: 4}) {
		t.Fatal(calls, s.Stats())
	}
}

func TestIdleCadenceAndResume(t *testing.T) {
	var c idleClock
	start := time.Unix(0, 0)
	c.packet(start)
	mark := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	for _, tc := range []struct {
		ms     int
		frames int
	}{{10, 0}, {39, 0}, {41, 1}, {51, 0}, {90, 2}, {99, 0}} {
		count := 0
		for c.due(mark(tc.ms)) {
			count++
		}
		if count != tc.frames {
			t.Fatalf("at %d ms emitted %d frames, want %d", tc.ms, count, tc.frames)
		}
	}
	c.packet(mark(99))
	if c.due(mark(120)) || !c.due(mark(139)) {
		t.Fatal("idle deadline after real packet")
	}
}
