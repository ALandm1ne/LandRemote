package main

import (
	"landremote/internal/inputwire"
	"sync"
	"time"
)

const foregroundTTL = 2 * time.Second

type foregroundChallenge struct {
	message inputwire.MobileGuard
	issued  time.Time
}
type mobileForeground struct {
	mu            sync.Mutex
	epoch, seq    uint64
	presented     inputwire.FrameRef
	previous      inputwire.MobileGuard
	pending       [8]foregroundChallenge
	last, expires time.Time
	revoked       bool
	timer         *time.Timer
	now           func() time.Time
	close         func()
}

func (f *mobileForeground) present(epoch uint64, ref inputwire.FrameRef) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revoked || epoch == 0 || !ref.Valid() || f.epoch != 0 && (epoch != f.epoch || ref.SourceRevision != f.presented.SourceRevision || ref.DisplayRevision != f.presented.DisplayRevision || ref.FrameSerial <= f.presented.FrameSerial) {
		return false
	}
	f.epoch, f.presented = epoch, ref
	return true
}
func (f *mobileForeground) issue() (inputwire.MobileGuard, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if !f.revoked && f.epoch != 0 && (f.seq == 0 || now.Sub(f.last) >= 500*time.Millisecond) && f.seq != ^uint64(0) {
		for i, c := range f.pending {
			if c.message.RequestSeq == 0 || now.Sub(c.issued) >= foregroundTTL {
				f.seq++
				f.last = now
				m := inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, InputEpoch: f.epoch, RequestSeq: f.seq, FrameRef: f.presented}
				f.pending[i] = foregroundChallenge{m, now}
				return m, true
			}
		}
	}
	return inputwire.MobileGuard{}, false
}
func (f *mobileForeground) accept(m inputwire.MobileGuard) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	p := f.previous
	if f.revoked || m.Op != inputwire.OpForegroundReply || m.InputEpoch != f.epoch || m.RequestSeq <= p.RequestSeq ||
		m.FrameRef != f.presented || m.FrameSerial <= p.FrameSerial || m.PresentID <= p.PresentID ||
		p.RequestSeq != 0 && (!now.Before(f.expires) || m.VisibilityEpoch != p.VisibilityEpoch || m.WindowGeneration != p.WindowGeneration || m.FocusGeneration != p.FocusGeneration) {
		return false
	}
	if _, err := inputwire.EncodeMobileGuard(m, inputwire.ControllerToHost); err != nil {
		return false
	}
	for i, c := range f.pending {
		if c.message.RequestSeq != m.RequestSeq {
			continue
		}
		f.pending[i] = foregroundChallenge{}
		if now.Before(c.issued) || now.Sub(c.issued) >= foregroundTTL || m.FrameSerial < c.message.FrameSerial {
			return false
		}
		f.previous, f.expires = m, c.issued.Add(foregroundTTL)
		if f.timer != nil {
			f.timer.Stop()
		}
		f.timer = time.AfterFunc(f.expires.Sub(now), f.expire)
		return true
	}
	return false
}
func (f *mobileForeground) expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revoked {
		return
	}
	if left := f.expires.Sub(f.now()); left > 0 {
		f.timer = time.AfterFunc(left, f.expire)
		return
	}
	f.revokeLocked()
}
func (f *mobileForeground) revokeLocked() {
	if f.revoked {
		return
	}
	f.revoked = true
	if f.timer != nil {
		f.timer.Stop()
	}
	if f.close != nil {
		f.close()
	}
}
func (f *mobileForeground) revoke() { f.mu.Lock(); defer f.mu.Unlock(); f.revokeLocked() }
func (f *mobileForeground) live(epoch uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.expires.IsZero() && !f.now().Before(f.expires) {
		f.revokeLocked()
	}
	return !f.revoked && f.previous.RequestSeq != 0 && epoch == f.epoch
}
func (f *mobileForeground) matches(ref inputwire.FrameRef) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.revoked && ref == f.presented
}
