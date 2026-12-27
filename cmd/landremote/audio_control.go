package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

// audioControl serializes local commands. Only current is read on the PCM path.
// mirror is for old viewer APIs and reflects *applied* mute changes.
type audioControl struct {
	mu           sync.Mutex
	current      atomic.Pointer[winaudio.PlaybackAuthorization]
	mute         audio.MuteState
	mirror       *atomic.Bool
	muteRevision uint64
	lastEpoch    uint64
	sink         *winaudio.RenderSink
	state        winaudio.PlaybackInitState
}

func newAudioControl(mirror *atomic.Bool) *audioControl {
	if mirror == nil {
		mirror = new(atomic.Bool)
	}
	c := &audioControl{mirror: mirror}
	muted := c.mute.Set(mirror.Load())
	c.current.Store(&winaudio.PlaybackAuthorization{
		Revision: 1, Barrier: 1, Volume: 100, Muted: muted.Muted,
	})
	return c
}

// The native fence and publication must never be reordered. These calls only
// touch the shared control block and signal the owner. No device I/O under mu.
func (c *audioControl) publishLocked(next winaudio.PlaybackAuthorization) {
	old := c.current.Load()
	if old.Closing || *old == next {
		return
	}
	// A nonzero gain change invalidates old converted frames but needn't
	// discard the queue or decoder history.
	gainOnly := *old
	gainOnly.Volume = next.Volume
	if gainOnly != next || (old.Volume == 0) != (next.Volume == 0) {
		next.Barrier++
	}
	next.Revision++
	managed := c.sink != nil && c.state == winaudio.PlaybackManaged
	if managed {
		_ = c.sink.InvalidateAuthorization(next.Revision, next.Closing)
	}
	c.current.Store(&next)
	if managed {
		_ = c.sink.NotifyAuthorization(next.Revision, next.Barrier)
	}
	if next.Muted != old.Muted {
		c.muteRevision = next.Revision
		if !managed {
			if c.sink != nil {
				c.sink.SetMuted(next.Muted)
			}
			c.mirror.Store(next.Muted)
		}
	}
	if next.Closing {
		c.state = winaudio.PlaybackClosing
	}
}

func (c *audioControl) setMuted(muted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	if !a.Closing {
		a.Muted = c.mute.Set(muted).Muted
		c.publishLocked(a)
	}
}

func (c *audioControl) toggle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	if !a.Closing {
		a.Muted = c.mute.Toggle().Muted
		c.publishLocked(a)
	}
	return c.mirror.Load()
}

func (c *audioControl) acknowledgeMute(applied uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if applied >= c.muteRevision {
		c.mirror.Store(c.current.Load().Muted)
	}
}

// A pending request is not an acknowledgment. Never hold model, pipe or
// controller locks while waiting for an uncancellable native call.
func (c *audioControl) waitMute(ctx context.Context, muted bool) bool {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		c.mu.Lock()
		a := c.current.Load()
		applied := c.sink == nil || c.state == winaudio.PlaybackInjected ||
			c.sink.RouteSnapshot().AppliedRevision >= c.muteRevision
		ok := !a.Closing && a.Muted == muted
		if ok && applied {
			c.mirror.Store(a.Muted)
		}
		c.mu.Unlock()
		if !ok || applied {
			return ok
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func (c *audioControl) setVolume(volume int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	a.Volume = uint32(max(0, min(100, volume)))
	c.publishLocked(a)
}

func (c *audioControl) setSession(allowed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	a.SessionAllowed = allowed
	c.publishLocked(a)
}

// Stop sending real PCM to the old endpoint before a preference write can
// block. Only a successfully saved, sequenced route can grant it again.
func (c *audioControl) suspendOutput() {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	a.PreferenceVerified = false
	c.publishLocked(a)
}

// The initial request is installed before opening even a silent endpoint.
// A later explicit selection gets a new sequence even for the same ID.
func (c *audioControl) route(r outputRequest) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	if a.Closing || r.seq <= a.RouteSeq || !validOutputID(r.id) {
		return false
	}
	a.RouteSeq, a.RequestedID, a.PreferenceVerified = r.seq, r.id, true
	c.publishLocked(a)
	return true
}

type mediaReadToken struct{ Epoch uint64 }

func (c *audioControl) reserveEpoch(epoch uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	if a.Closing || epoch <= c.lastEpoch {
		return false
	}
	c.lastEpoch = epoch
	a.MediaEpoch, a.MediaAllowed = epoch, false
	c.publishLocked(a)
	return true
}

// A reader can only enable a token issued for this particular attempt.
// Revocation clears its identity, so a late OnTrack cannot re-enable it.
func (c *audioControl) authorize(token mediaReadToken, allowed bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	if token.Epoch == 0 || a.Closing || a.MediaEpoch != token.Epoch {
		return false
	}
	a.MediaAllowed = allowed
	if !allowed {
		a.MediaEpoch = 0
	}
	c.publishLocked(a)
	return true
}

func (c *audioControl) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := *c.current.Load()
	a.Closing, a.MediaAllowed, a.MediaEpoch = true, false, 0
	c.publishLocked(a)
}

func (c *audioControl) closed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mirror.Store(c.mute.Load().Muted)
	c.state = winaudio.PlaybackClosed
	c.sink = nil
}

type shutdownSink interface {
	CloseContext(context.Context) error
	Done() <-chan struct{}
}

// A timeout only transfers the wait to the viewer reservation. The native
// owner retains its resources until Done, including during lease handoff.
func shutdownAudio(cancel context.CancelFunc, workerDone <-chan struct{}, sink shutdownSink, pending func(<-chan struct{})) {
	cancel()
	<-workerDone
	if sink == nil {
		return
	}
	wait, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	_ = sink.CloseContext(wait)
	done := sink.Done()
	select {
	case <-done:
	default:
		if pending != nil {
			pending(done)
		} else {
			<-done
		}
	}
}
