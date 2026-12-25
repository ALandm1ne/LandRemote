package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/winclipboard"
)

func TestClipboardDesktopGate(t *testing.T) {
	state := hostOrdinaryDesktop
	station := true
	gate := clipboardDesktopGate{desktop: func() string { return state }, station: func() bool { return station }}
	last := gate.current()
	for _, blocked := range []string{hostLoginScreen, hostDesktopUnknown, hostDesktopSwitching, "UAC", "station"} {
		station = blocked != "station"
		state = blocked
		if !station {
			state = hostOrdinaryDesktop
		}
		if gate.current() != 0 {
			t.Fatal("desktop still authorized")
		}
		state, station = hostOrdinaryDesktop, true
		if n := gate.current(); n <= last || gate.current() != n {
			t.Fatal("reused desktop revision")
		} else {
			last = n
		}
	}
}

// Exercise policy application on both sides without a Windows listener.
// The host's input lease has its own TestSharingProbesPreservePresentedLoginInput.
func TestClipboardSuspensionClearsAssemblies(t *testing.T) {
	for _, controller := range []bool{false, true} {
		b, c, _ := loopSharing(t)
		var locked atomic.Bool
		b.desktopState = func() string {
			if locked.Load() {
				return hostLoginScreen
			}
			return hostOrdinaryDesktop
		}
		s := newSharingEpoch(t.Context(), b, preferencesFor(t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), b.controllerGate(), true, false, controller)
		s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true})
		s.activate()
		defer s.close()
		ready := func() bool { g := s.clipboardGrant(); return s.clipAllowed(g, clipboardwire.KindText) }
		sharingWait(t, "ordinary desktop", ready)
		frames, err := clipboardwire.EncodeItem(clipboardwire.Item{Kind: clipboardwire.KindText, Origin: "peer", UpdateID: 9, Text: strings.Repeat("a", clipboardwire.MaxChunkPayload+1)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Push(frames[0]); err != nil {
			t.Fatal(err)
		}
		old := s.clipboardGrant()
		locked.Store(true)
		sharingWait(t, "listener stopped", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.paused && s.applied.Load() == nil })
		c.copy(winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "private"}})
		locked.Store(false)
		sharingWait(t, "fresh baseline", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.resets >= 2 && !c.paused && c.baseline == c.seq && ready()
		})
		if s.clipAllowed(old, clipboardwire.KindText) {
			t.Fatal("stale grant")
		}
		if _, err = c.Push(frames[1]); err == nil || len(c.writes) != 0 {
			t.Fatal("resumed old assembly")
		}
		s.close()
	}
}

type failedClipboard struct {
	sessionWatcher
	done chan struct{}
}

func (f *failedClipboard) Done() <-chan struct{} { return f.done }

func TestClipboardLossIsIndependent(t *testing.T) {
	b, _, _ := loopSharing(t)
	start := b.watch
	gone := make(chan struct{})
	b.watch = func(o winclipboard.Options) (sessionWatcher, error) {
		w, e := start(o)
		return &failedClipboard{w, gone}, e
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := newSharingEpoch(ctx, b, preferencesFor(t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), b.controllerGate(), true, true, true)
	s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true, Files: true})
	s.activate()
	defer s.close()
	sharingWait(t, "active watcher", func() bool { return s.applied.Load() != nil })
	close(gone)
	sharingWait(t, "failed watcher", func() bool { return s.unavailable.Load() && s.applied.Load() == nil })
	if s.ctx.Err() != nil || s.grant().Clipboard || !s.grant().Files || s.clipboardGrant().Files {
		t.Fatal("incorrect failure isolation")
	}
}
