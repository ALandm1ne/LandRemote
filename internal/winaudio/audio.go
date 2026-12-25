// Package winaudio captures the Windows console mix and renders to selectable outputs.
package winaudio

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"landremote/internal/audio"
)

var ErrUnavailable = errors.New("audio requires the native Windows build: use tools/media-go.ps1")

// OutputDevice identifies a local render endpoint. ID is opaque and may be
// passed back to SetOutputDevice. IsDefault refers to the console role.
type OutputDevice struct {
	ID, Name          string
	IsDefault, Active bool
}

type LogFunc func(format string, args ...any)
type CaptureConfig struct {
	Logf LogFunc
	// OnFrame borrows one 20 ms stereo frame until the callback returns.
	OnFrame func(pcm []float32, silent bool) error
}
type CaptureStats struct{ Frames, SilentFrames uint64 }

// Run reports the frames delivered by this capture session, including idle silence.
func (cfg CaptureConfig) Run(ctx context.Context) (CaptureStats, error) {
	var stats CaptureStats
	if cfg.OnFrame == nil {
		return stats, RunLoopbackCapture(ctx, cfg.Logf, nil)
	}
	err := RunLoopbackCapture(ctx, cfg.Logf, func(pcm []float32, silent bool) error {
		stats.Frames++
		if silent {
			stats.SilentFrames++
		}
		return cfg.OnFrame(pcm, silent)
	})
	return stats, err
}

type RenderConfig struct {
	Logf LogFunc
	// PullFrame fills a borrowed 20 ms stereo frame. False requests silence.
	PullFrame func(dst []float32) bool
}

func (cfg RenderConfig) Open(ctx context.Context) (*RenderSink, error) {
	return OpenRenderSink(ctx, cfg.Logf, cfg.PullFrame)
}

type RenderStats struct {
	FramesPulled, SilentFrames, DeviceOpens uint64
}
type RenderSink struct {
	muted                atomic.Bool
	pulls, silent, opens atomic.Uint64
	cancel               context.CancelFunc
	done                 chan struct{}
	err                  error // published by closing done
	requests             chan deviceRequest
	output               atomic.Pointer[outputState]
	jitter               atomic.Pointer[audio.JitterBuffer]
}

func (s *RenderSink) SetMuted(muted bool) { s.muted.Store(muted) }
func (s *RenderSink) Muted() bool         { return s.muted.Load() }
func (s *RenderSink) Stats() RenderStats {
	return RenderStats{s.pulls.Load(), s.silent.Load(), s.opens.Load()}
}

// Close waits for the audio thread to release WASAPI. Call it outside PullFrame.
func (s *RenderSink) Close() error {
	if s.cancel == nil {
		return ErrUnavailable
	}
	s.cancel()
	<-s.done
	return s.err
}

func (s *RenderSink) pull(dst []float32, pullFrame func([]float32) bool) bool {
	have := pullFrame(dst)
	s.pulls.Add(1)
	silent := !have || s.Muted() || audio.IsSilent(dst)
	if silent {
		clear(dst)
		s.silent.Add(1)
	}
	return silent
}

// The first idle frame follows a two-frame grace period. Subsequent deadlines
// advance on the media clock, independent of polling jitter.
type idleClock struct{ next time.Time }

func (c *idleClock) packet(now time.Time) { c.next = now.Add(2 * audio.FrameDuration) }
func (c *idleClock) due(now time.Time) bool {
	if now.Before(c.next) {
		return false
	}
	c.next = c.next.Add(audio.FrameDuration)
	return true
}
