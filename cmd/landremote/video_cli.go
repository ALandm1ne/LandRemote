package main

import (
	"context"
	"errors"
	"fmt"
	"landremote/internal/input"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
	"os"
	"sync/atomic"
	"time"
)

func printVideo(s string) { fmt.Fprintln(os.Stderr, s) }
func requireMedia() error {
	if !winmedia.Available {
		return errors.New("native video unavailable: build with tools/media-go.ps1; P0 selftest is unchanged")
	}
	return nil
}

func startStream(parent context.Context, peer *sshPeer, ep endpoint, source, mode string, policy pairPolicy, redact bool) (resultErr error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if !validControlMode(mode) {
		return errControlMode
	}
	command := "video-bridge"
	if mode != "" {
		if err := policy.check(); err != nil {
			return err
		}
		command += " --control-mode " + mode
	}
	remote, e := peer.startCommand(ctx, ep.IP, command)
	if e != nil {
		return e
	}
	defer func() {
		// Finish closes stdin. Give the bridge time to forward even a failure
		// record to the viewer before forcibly ending a stalled helper.
		watch := time.AfterFunc(3*time.Second, cancel)
		err := remote.Finish()
		watch.Stop()
		if resultErr == nil && err != nil {
			resultErr = fmt.Errorf("controller signaling helper: %w", err)
		}
	}()
	ready, end := context.WithTimeout(ctx, sessionTimeout)
	_, e = expect(ready, remote, "bridge-ready")
	end()
	if e != nil {
		return e
	}
	fmt.Fprintf(os.Stderr, "On the laptop, in the signed-in desktop's PowerShell, run:\n  & '%s' view\n", peer.program)
	wait, end := context.WithTimeout(ctx, viewerWait)
	_, e = expect(wait, remote, "viewer-ready")
	end()
	if e != nil {
		return fmt.Errorf("waiting for interactive viewer: %w", e)
	}
	opt := videoOptions{source: source, ControlMode: mode, policy: policy, redact: redact, log: printVideo}
	if mode == "desktop" && source == "desktop" {
		opt.liveDevice = func() input.Device { return wininput.NewSendInput() }
	}
	return runVideo(ctx, remote, ep, peer.ip, opt)
}
func localPreview(parent context.Context, d time.Duration) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var timed atomic.Bool
	var count atomic.Int64
	var last atomic.Uint32
	q := make(chan winmedia.Sample, 4)
	var key atomic.Bool
	key.Store(true)
	source := make(chan error, 1)
	go func() {
		e := winmedia.Source(ctx, "pattern", &key, func(s winmedia.Sample) error {
			select {
			case q <- s:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, printVideo)
		source <- e
		cancel()
	}()
	var timer *time.Timer
	e := winmedia.Sink(ctx, true, q, func(b []byte, shown bool) {
		if shown {
			if v, ok := winmedia.ReadCounter(b); ok {
				last.Store(v)
				if count.Add(1) == 1 && d > 0 {
					timer = time.AfterFunc(d, func() { timed.Store(true); cancel() })
				}
			}
		}
	}, printVideo)
	if timer != nil {
		timer.Stop()
	}
	cancel()
	se := <-source
	fmt.Fprintf(os.Stderr, "synthetic preview: %d decoded counter frames presented, last=%d\n", count.Load(), last.Load())
	if se != nil && !errors.Is(se, context.Canceled) {
		return se
	}
	if errors.Is(e, winmedia.ErrWindowClosed) || timed.Load() {
		return nil
	}
	return e
}
