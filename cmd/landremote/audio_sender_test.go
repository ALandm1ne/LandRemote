package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

func TestEpochAudioQueuePressure(t *testing.T) {
	s := newEpochAudioSender(t.Context(), 7)
	defer s.revoke()
	var pcm [audio.FrameFloats]float32
	for i := 1; i <= 100; i++ {
		pcm[0], pcm[len(pcm)-1] = float32(i), -float32(i)
		if err := s.samples(pcm[:], false); err != nil {
			t.Fatal(err)
		}
		clear(pcm[:]) // the capture owner immediately reuses this memory
		if i == 52 {
			for _, n := range []uint64{300, 2} {
				if err := s.gap(n); err != nil {
					t.Fatal(err)
				}
			}
		}
		if s.size > 4 {
			t.Fatal("unbounded queue")
		}
	}
	var item epochAudioItem
	if !s.take(&item) || item.Generation != 7 || item.GapFrames != 97+302 || !audio.IsExactSilence(item.Frame[:]) {
		t.Fatalf("missing coalesced prefix, gap=%d", item.GapFrames)
	}
	for i := 98; i <= 100; i++ {
		if !s.take(&item) || item.GapFrames != 0 || item.Frame[0] != float32(i) || item.Frame[len(item.Frame)-1] != -float32(i) {
			t.Fatalf("lost or reordered frame %d", i)
		}
	}
	if s.take(&item) || s.items != [4]epochAudioItem{} {
		t.Fatal("retained consumed PCM")
	}
	if err := s.gap(math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.gap(1), errGapOverflow) {
		t.Fatal("wrapped gap")
	}
}

type senderTrace struct {
	writeFrame func() error
	stamp      uint32
	writes     int
}

func (t *senderTrace) advanceSilence(samples uint32) { t.stamp += samples }

func (t *senderTrace) write(_ []byte, samples uint32) error {
	t.writes++
	if t.writeFrame != nil {
		if err := t.writeFrame(); err != nil {
			return err
		}
	}
	t.stamp += samples
	return nil
}

func TestEpochAudioClockAndRevocation(t *testing.T) {
	s := newEpochAudioSender(t.Context(), 3)
	defer s.revoke()
	enc, err := audio.NewEncoder(0)
	if err != nil {
		t.Fatal(err)
	}
	track := senderTrace{stamp: math.MaxUint32 - 200}
	w := epochAudioWriter{sender: s, track: &track, encoder: enc}
	send := func(n uint64, silent bool, at time.Time) {
		t.Helper()
		if err := w.send(&epochAudioItem{Generation: 3, GapFrames: n, Silent: silent, queuedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	start := track.stamp
	for range 6 {
		send(0, true, time.Now())
	}
	large := uint64(math.MaxUint64 - 1)
	send(large, false, time.Time{})
	send(0, true, time.Now())
	if w.silentFrames != math.MaxUint64 || track.writes != 5 || track.stamp != start+uint32((large+7)*audio.FrameSamples) {
		t.Fatalf("gap or DTX wrap, writes=%d stamp=%d silence=%d", track.writes, track.stamp, w.silentFrames)
	}
	start = track.stamp
	send(0, false, time.Now().Add(-time.Second))
	send(0, false, time.Now())
	if track.writes != 6 || w.silentFrames != 0 || track.stamp != start+2*audio.FrameSamples {
		t.Fatal("stale burst or double advancement")
	}
	if w.send(&epochAudioItem{Generation: 2, GapFrames: 1}) == nil {
		t.Fatal("stale generation")
	}
	start = track.stamp
	s.revoke()
	if s.gap(1) == nil || w.send(&epochAudioItem{Generation: 3, GapFrames: 1}) == nil || track.stamp != start {
		t.Fatal("gap after revocation")
	}
}

func TestPeerCloseUnblocksAudioAndClipboard(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	epCtx, stop := context.WithCancel(ctx)
	defer stop()
	s := newEpochAudioSender(epCtx, 9)
	clipCtx, stopClip := context.WithCancel(epCtx)
	defer stopClip()
	share := &sharingEpoch{ctx: clipCtx, stop: stopClip}
	share.active.Store(true)
	var stores atomic.Int32
	share.closeStore = func() error { stores.Add(1); return nil }
	unblocked, writing := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(unblocked) })
	defer unblock()
	track := &senderTrace{writeFrame: func() error {
		close(writing)
		<-unblocked // like a blocked RTP write, cancellation alone has no effect
		return nil
	}}
	ep := &activeVideoHostEpoch{audio: s, cancel: stop, done: make(chan struct{}), closePeer: func() {
		share.closeWithPeer(func() {
			if s.check() == nil || epCtx.Err() == nil || clipCtx.Err() == nil || share.active.Load() {
				t.Error("transport closed before stopping admission")
			}
			unblock()
		})
	}}
	share.workers.Go(func() { <-unblocked })
	ep.workers.Go(func() { <-unblocked }) // RTCP read
	pressure := make(chan struct{})
	ep.workers.Go(func() {
		s.run(track, func(c context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
			var pcm [audio.FrameFloats]float32
			pcm[0] = 1
			if cfg.Backend != winaudio.CaptureBackendEndpoint || cfg.OnFrame != nil || cfg.Hooks.AuthorizeStart() != nil {
				return winaudio.CaptureStats{}, errors.New("unexpected capture configuration")
			}
			if err := cfg.Hooks.OnSamples(pcm[:], false); err != nil {
				return winaudio.CaptureStats{}, err
			}
			select {
			case <-writing:
			case <-c.Done():
				return winaudio.CaptureStats{}, c.Err()
			}
			for range 100 {
				if err := cfg.Hooks.OnSamples(pcm[:], false); err != nil {
					return winaudio.CaptureStats{}, err
				}
			}
			close(pressure)
			<-c.Done()
			return winaudio.CaptureStats{}, c.Err()
		}, nil, func(msg string) { t.Error(msg) })
	})
	simAwait(t, ctx, pressure)
	go ep.finish("setup_exit")
	simAwait(t, ctx, ep.done)
	ep.clearActiveEpoch("already_closed")
	share.beginStop()
	share.finishClose()
	if stores.Load() != 1 || s.size != 0 || s.items != [4]epochAudioItem{} || track.writes != 1 || track.stamp != audio.FrameSamples {
		t.Fatal("leaked workers, queue data, or post-revocation gap")
	}
}

func TestAudioWriterFailureKeepsVideo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := newEpochAudioSender(ctx, 5)
	track := &senderTrace{writeFrame: func() error { return errors.New("write failed") }}
	var logged bool
	s.run(track, func(c context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
		var pcm [audio.FrameFloats]float32
		if err := cfg.Hooks.OnSamples(pcm[:], true); err != nil {
			return winaudio.CaptureStats{}, err
		}
		<-c.Done()
		return winaudio.CaptureStats{}, c.Err()
	}, nil, func(msg string) { logged = msg == "audio: capture or encode stopped" })
	if ctx.Err() != nil || s.check() == nil || !logged || track.writes != 1 {
		t.Fatal("audio failure did not stop only capture")
	}
}
