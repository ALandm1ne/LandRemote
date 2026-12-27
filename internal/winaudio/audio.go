// Package winaudio captures the Windows console mix and renders to selectable outputs.
package winaudio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/audio"
)

var ErrUnavailable = errors.New("audio requires the native Windows build: use tools/media-go.ps1")

var (
	ErrCaptureUnavailable         = fmt.Errorf("audio capture unavailable: %w", ErrUnavailable)
	ErrProcessLoopbackUnavailable = fmt.Errorf("process loopback unavailable: %w", ErrCaptureUnavailable)
)

// OutputDevice identifies a local render endpoint. ID is opaque and may be
// passed back to SetOutputDevice. IsDefault refers to the console role.
type OutputDevice struct {
	ID, Name          string
	IsDefault, Active bool
}

type LogFunc func(format string, args ...any)

type CaptureBackend uint8

const (
	CaptureBackendEndpoint CaptureBackend = iota
	CaptureBackendProcessLoopback
)

// EnterStart reserves a start operation, returning a release function.
// It must not hold the authorization lock across WASAPI Start.
type CaptureHooks struct {
	AuthorizeStart     func() error
	EnterStart         func() (leave func(), ok bool)
	ValidateAfterStart func() error
	CheckActive        func() error
	// OnSamples borrows exactly one stereo 20 ms frame until it returns.
	OnSamples func(stereo48 []float32, silent bool) error
	OnGap     func(frames20ms uint64) error
}

type CaptureConfig struct {
	Logf LogFunc
	// OnFrame borrows one 20 ms stereo frame until the callback returns.
	OnFrame func(pcm []float32, silent bool) error
	Backend CaptureBackend
	Hooks   CaptureHooks
}

type CaptureStats struct {
	Frames, SilentFrames                                             uint64
	RealFrames, PaddedFrames, SynthFrames, GapFrames, DroppedSamples uint64
	DeviceOpens, ProcessOpens, EndpointOpens, Reopens                uint64
	Discontinuities, TimestampErrors, WaitTimeouts                   uint64
}

// Run reports the frames delivered by this capture session, including idle silence.
func (cfg CaptureConfig) Run(ctx context.Context) (CaptureStats, error) {
	return runCapture(ctx, cfg)
}

// RunLoopbackCapture is the legacy default console endpoint entry point.
func RunLoopbackCapture(ctx context.Context, logf LogFunc, onFrame func([]float32, bool) error) error {
	_, err := runCapture(ctx, CaptureConfig{Logf: logf, OnFrame: onFrame})
	return err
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
	muted                audio.MuteState // low-level API only
	pulls, silent, opens atomic.Uint64
	cancel               context.CancelFunc
	stopping             <-chan struct{}
	done                 chan struct{}
	err                  error // published by closing done
	requests             chan deviceRequest
	playout              playoutState

	opts          RoutedRenderOptions
	managed       bool
	changed, wake chan struct{}
	intent        atomic.Pointer[RouteIntent]
	route         atomic.Pointer[RouteSnapshot]
	auth          atomic.Pointer[PlaybackAuthorization]
	closing       atomic.Bool
	// Only short control-block operations run under mu, never COM or a callback.
	mu          sync.Mutex
	control     renderControl
	fence       uint64
	requestedAt time.Time
	blocked     bool
	stopMonitor chan struct{}
	monitorDone chan struct{}
}

func (s *RenderSink) Muted() bool {
	if a := s.auth.Load(); a != nil {
		return a.Muted
	}
	return s.muted.Load().Muted
}
func (s *RenderSink) Stats() RenderStats {
	return RenderStats{s.pulls.Load(), s.silent.Load(), s.opens.Load()}
}

// Close waits for the audio thread to release WASAPI. Call it outside PullFrame.
func (s *RenderSink) Close() error {
	return s.CloseContext(context.Background())
}

func (s *RenderSink) pull(dst []float32, pullFrame func([]float32) bool) bool {
	have := pullFrame(dst)
	s.pulls.Add(1)
	silent := !have || s.Muted() || audio.IsExactSilence(dst)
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
