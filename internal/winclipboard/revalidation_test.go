package winclipboard

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/clipboardwire"
)

type contendedClipboard struct {
	fileMemoryClip
	attempts atomic.Int32
	busy     int32
	stall    chan struct{}
}

func (m *contendedClipboard) readHDROP(owner uintptr, gate func() bool) (Content, uint32, error) {
	if m.attempts.Add(1) <= m.busy {
		return Content{}, 0, clipboardwire.ErrFileBusy
	}
	if m.stall != nil {
		<-m.stall
	}
	return m.fileMemoryClip.readHDROP(owner, gate)
}

func pendingCopy(t *testing.T) (*contendedClipboard, Content, *atomic.Int32) {
	t.Helper()
	clip := &contendedClipboard{}
	clip.seq = 1
	clip.content = Content{fileOwner: 9, LocalPaths: []string{"x"}, Item: clipboardwire.Item{Kind: clipboardwire.KindFileList}}
	var revoked atomic.Int32
	w := &Watcher{ops: clip, opts: Options{LazyFiles: true, Allowed: func() bool { return true }, InvalidateFiles: func() { revoked.Add(1) }}}
	w.ResetBaseline()
	clip.seq++
	c, err := w.Read()
	if err != nil {
		t.Fatal(err)
	}
	revoked.Store(0)
	clip.seq++
	if !c.FileCurrent() || c.identity.ValidateRead(t.Context()) != clipboardwire.ErrFileBusy {
		t.Fatal("unbound enumeration became a read grant")
	}
	c.identity.sameSource = func(ok func() bool) bool { return ok() }
	return clip, c, &revoked
}

func TestRevalidationCoalesced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clip, c, revoked := pendingCopy(t)
		clip.busy = 2
		done := make(chan bool, 12)
		for range cap(done) {
			go func() { done <- c.FileCurrent() }()
		}
		synctest.Wait()
		if state := c.FileIdentity(); !state.Checking || state.Validity != FilePending {
			t.Fatal(state)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if e := c.identity.ValidateRead(ctx); !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal(e)
		}
		for range cap(done) {
			if !<-done {
				t.Fatal("transient failure killed lease")
			}
		}
		if clip.attempts.Load() != 3 || revoked.Load() != 0 || c.FileIdentity().Validity != FileValid {
			t.Fatal("retries", clip.attempts.Load(), revoked.Load())
		}
	})
}

func TestRevalidationDeadlineAndLateResponse(t *testing.T) {
	for _, stall := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			clip, c, revoked := pendingCopy(t)
			if stall {
				clip.stall = make(chan struct{})
			} else {
				clip.busy = 50
			}
			start := time.Now()
			if c.FileCurrent() || time.Since(start) != recheckBudget || revoked.Load() != 1 {
				t.Fatal("deadline", time.Since(start), revoked.Load())
			}
			if stall {
				close(clip.stall)
			} else if clip.attempts.Load() != 6 {
				t.Fatal("nested retries", clip.attempts.Load())
			}
			synctest.Wait()
			if c.FileCurrent() || c.FileIdentity().Cause != clipboardwire.RevokeUnverifiable || revoked.Load() != 1 {
				t.Fatal("late identity revived")
			}
		})
	}
}

func TestRevalidationNotificationBeforeBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clip, c, revoked := pendingCopy(t)
		c.identity.sameSource = nil
		w := c.identity.watcher
		if _, err := w.Read(); err != ErrNoUpdate {
			t.Fatal("same HDROP re-announced", err)
		}
		time.Sleep(2 * recheckBudget)
		if !c.FileCurrent() || revoked.Load() != 0 || c.FileIdentity().Validity != FilePending {
			t.Fatal("enumeration blocked on its own snapshot", c.FileIdentity())
		}
		if err := c.identity.ValidateRead(t.Context()); err != clipboardwire.ErrFileBusy {
			t.Fatal("unbound read", err)
		}
		c.identity.sameSource = func(func() bool) bool { return false }
		if err := c.identity.ValidatePublication(t.Context()); err == nil || revoked.Load() != 1 || clip.attempts.Load() != 2 {
			t.Fatal("publication skipped identity check after binding", err, c.FileIdentity())
		}
	})
}
