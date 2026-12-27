package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

func TestAudioCommitFence(t *testing.T) {
	t.Run("monotonic", func(t *testing.T) {
		start := time.Now()
		for _, ms := range []int{199, 200, 201} {
			now := start.Add(time.Duration(ms) * time.Millisecond)
			gate := newAudioCommitGate(t.Context(), 7, func() time.Time { return now }, start)
			if _, ok := gate.TryEnter(commitStart, 6); ok {
				t.Fatal("wrong generation admitted")
			}
			leave, ok := gate.TryEnter(commitRead, 7)
			if ok != (ms == 199) {
				t.Fatalf("lease at %d ms admitted=%v", ms, ok)
			}
			if ok {
				leave()
				leave()
				now = start.Add(200 * time.Millisecond)
			}
			if gate.renew(now) || gate.active() {
				t.Fatal("late verification revived expired gate")
			}
			select {
			case <-gate.revoked:
			default:
				t.Fatal("lease expiry left admission open")
			}
		}
	})

	for _, tc := range []struct {
		name  string
		stage audioCommitStage
	}{
		{"Start", commitStart}, {"Read", commitRead}, {"Enqueue", commitEnqueue}, {"Encode", commitEncode}, {"WriteRTP", commitWriteRTP}, {"Gap", commitGap}, {"DTX6", commitGap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newEpochAudioSender(t.Context(), 7)
				gate := s.gate
				if !gate.attach() {
					t.Fatal("no capture owner")
				}
				var trace senderTrace
				entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				gate.afterEnter = func(stage audioCommitStage) {
					if stage == tc.stage {
						close(entered)
						<-resume
					}
				}
				go func() {
					defer close(done)
					s.run(&trace, func(ctx context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
						var stats winaudio.CaptureStats
						h := cfg.Hooks
						if err := h.AuthorizeStart(); err != nil {
							return stats, err
						}
						leave, ok := h.EnterStart()
						if !ok {
							return stats, context.Canceled
						}
						leave()
						if err := h.ValidateAfterStart(); err != nil {
							return stats, err
						}
						var frame [audio.FrameFloats]float32
						if tc.name == "Gap" {
							if err := h.OnGap(17); err != nil {
								return stats, err
							}
						} else {
							if tc.name == "DTX6" {
								for range 5 {
									if err := h.OnSamples(frame[:], true); err != nil {
										return stats, err
									}
									time.Sleep(audio.FrameDuration)
								}
							}
							if err := h.OnSamples(frame[:], tc.name == "DTX6"); err != nil {
								return stats, err
							}
						}
						<-ctx.Done()
						return stats, ctx.Err()
					}, nil, func(msg string) { t.Error(msg) })
				}()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("stage never reached")
				}
				s.revoke()
				s.revoke()
				<-gate.revoked
				for stage := commitStart; stage <= commitGap; stage++ {
					if _, ok := gate.TryEnter(stage, 7); ok {
						t.Fatal("admitted after revoke", stage)
					}
				}
				synctest.Wait()
				if gate.state != commitRevoking || gate.inFlight == 0 {
					t.Fatal("lost in-flight operation")
				}
				if tc.stage == commitEncode && gate.inFlight != 1 {
					t.Fatal("send ticket spans encode")
				}
				select {
				case <-gate.drained:
					t.Fatal("premature drain")
				default:
				}
				close(resume)
				<-done
				if gate.state != commitRevoking || gate.inFlight != 0 {
					t.Fatal("did not wait for native closure")
				}
				gate.nativeClosed()
				<-gate.drained
				want := 0
				if tc.stage == commitWriteRTP {
					want = 1
				}
				if tc.name == "DTX6" {
					want = 5
				}
				if trace.writes != want || gate.state != commitRevoked || s.items != [4]epochAudioItem{} {
					t.Fatal("post-revoke output or retained PCM", trace.writes)
				}
			})
		})
	}
	t.Run("PC-close", func(t *testing.T) {
		s := newEpochAudioSender(t.Context(), 41)
		leave, ok := s.gate.TryEnter(commitWriteRTP, 41)
		if !ok {
			t.Fatal("first packet denied")
		}
		ep := activeVideoHostEpoch{audio: s, cancel: func() {}, done: make(chan struct{}), closePeer: func() {
			if !errors.Is(s.check(), context.Canceled) {
				t.Fatal("PC closed before revoke")
			}
			select {
			case <-s.gate.drained:
				t.Fatal("in-flight write forgotten")
			default:
			}
			leave()
		}}
		ep.finish("link_lost")
		<-s.gate.drained
	})
}
