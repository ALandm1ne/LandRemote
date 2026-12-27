package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/winmedia"
)

func TestStartupCaptureSwitch(t *testing.T) {
	fatal := errors.New("encoder failed")
	for _, sourceErr := range []error{winmedia.ErrCaptureLost, winmedia.ErrOrdinaryDesktopUnavailable, context.Canceled, winmedia.ErrWindowClosed, fatal} {
		t.Run(sourceErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := new(pairedHostInput)
				s := hostDisplaySession{host: h}
				stopped := make(chan error, 1)
				starts := 0
				go func() {
					stopped <- h.runDesktopCapture(t.Context(), func(ctx context.Context) error {
						starts++
						if starts == 1 {
							<-ctx.Done()
							return sourceErr
						}
						return winmedia.ErrWindowClosed
					})
				}()
				synctest.Wait()
				resume, err := s.beforeTopologyChange(false)
				if err != nil {
					t.Fatal(err)
				}
				h.mu.Lock()
				capturePublished := h.captureDone != nil
				h.mu.Unlock()
				firstStarts := starts
				resume(false)
				got := <-stopped
				if firstStarts != 1 || capturePublished {
					t.Fatalf("before resume: starts=%d published=%t", firstStarts, capturePublished)
				}
				if sourceErr == winmedia.ErrWindowClosed || sourceErr == fatal {
					if got != sourceErr || starts != 1 {
						t.Fatal(got, starts)
					}
				} else if starts != 2 || got != winmedia.ErrWindowClosed {
					t.Fatal(got, starts)
				}
				if h.topologySwitching != nil || h.captureDone != nil {
					t.Fatal("capture gate leaked")
				}
			})
		})
	}
}

func TestFirstFrameBudgetAfterSwitch(t *testing.T) {
	start := time.Unix(100, 0)
	v := videoRecovery{verifiedAt: start}
	resume := start.Add(12 * time.Second)
	v.resumedAt.Store(resume.UnixNano())
	pli := func(time.Duration) {}
	check := func(after time.Duration, want string) {
		t.Helper()
		if got := v.check(resume.Add(after), defaultVideoRxTimeout, 0, false, pli); got != want {
			t.Fatalf("after %s: %q, want %q", after, got, want)
		}
	}
	check(3*time.Second, "")
	check(8*time.Second, "video_recovery_timeout")
	v.firstSampleAt.Store(start.UnixNano())
	v.lastRTPNano.Store(start.UnixNano())
	check(3*time.Second, "")
	check(defaultVideoRxTimeout, "rtp_timeout")
}

func TestStartupWaitCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := hostDisplaySession{startup: make(chan struct{}), superScreen: new(fakeSuperScreen), host: new(pairedHostInput)}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.prepareCapture(ctx) }()
		synctest.Wait()
		start := time.Now()
		resume, err := s.beforeTopologyChange(false)
		if err != nil || !start.Equal(time.Now()) {
			t.Fatal("waited for nonexistent capture", err)
		}
		resume(false)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
