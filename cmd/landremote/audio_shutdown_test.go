package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unsafe"

	"landremote/internal/winaudio"
)

type delayedAudioClose struct {
	entered chan struct{}
	done    chan struct{}
}

func TestAudioDiagnosticsBackpressure(t *testing.T) {
	d := newAudioDiagnostics()
	if bytes := unsafe.Sizeof(*d) + unsafe.Sizeof(audioDiagnostic{})*uintptr(cap(d.inbox)) + 64*512; bytes >= 1<<20 {
		t.Fatal("diagnostic storage exceeds budget", bytes)
	}
	event := winaudio.RenderEvent{At: time.Now(), Snapshot: winaudio.RouteSnapshot{
		ActiveID: "private-headset", RequestedID: "private-speaker",
		Revision: 3, AppliedRevision: 2,
	}}
	// Pause the consumer. Even a full queue and a concurrent slot update
	// must never delay the render owner.
	d.slotMu.Lock()
	d.enqueue(event)
	d.slotMu.Unlock()
	returned := make(chan struct{})
	go func() {
		for range cap(d.inbox) + 4 {
			d.enqueue(event)
		}
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("render waited on blocked diagnostic consumer")
	}
	if d.dropped.Load() != 5 || len(d.inbox) != cap(d.inbox) {
		t.Fatal("wrong dropped/queued counts", d.dropped.Load(), len(d.inbox))
	}
	entry := <-d.inbox
	if entry.DeviceSlot != 1 || entry.TargetSlot != 2 || strings.Contains(fmt.Sprint(entry), "private") {
		t.Fatal("unredacted diagnostic or invalid slot")
	}
	for i := range 70 {
		d.slot(fmt.Sprintf("private-%d", i))
	}
	if len(d.slots) != 64 || d.slot("") != 0 || d.slot("other") != 65 {
		t.Fatal("unbounded or unstable device index")
	}
}

func TestAudioEnumerationCannotBlockControl(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	v := &localViewer{outputSeq: 1}
	m := &trayModel{viewer: v}
	m.outputs.enumerate = func() ([]winaudio.OutputDevice, error) {
		close(started)
		<-release
		return nil, nil
	}
	returned := make(chan struct{})
	go func() {
		m.observeOutput(v, 1, audioOutputState{ActiveID: "headphones"})
		<-started
		m.scheduleOutputRefresh(true)
		m.mu.Lock()
		m.audioLocked().setMuted(true)
		m.mu.Unlock()
		close(returned)
	}()
	select {
	case <-returned:
		if !m.audioMuted.Load() {
			t.Fatal("mute did not reach local controller")
		}
	case <-time.After(time.Second):
		t.Fatal("control or output worker waited on enumeration")
	}
}

func (s *delayedAudioClose) CloseContext(context.Context) error {
	close(s.entered)
	return context.DeadlineExceeded
}
func (s *delayedAudioClose) Done() <-chan struct{} { return s.done }

func TestAudioShutdownWaitsForDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workerDone := make(chan struct{})
	sink := &delayedAudioClose{entered: make(chan struct{}), done: make(chan struct{})}
	ctl := newAudioControl(nil)
	v := &localViewer{playback: ctl, done: make(chan struct{}), cancel: cancel}
	m := &trayModel{ModelID: "test", viewer: v, playback: ctl}
	pending := make(chan struct{})
	released := make(chan bool, 1)
	go func() {
		ctl.close()
		shutdownAudio(cancel, workerDone, sink, func(done <-chan struct{}) {
			v.audioDone = done
			close(pending)
		})
		m.finishViewer(v, func() {
			// A real lease release can involve cross-process work. Simulate
			// a callback reading the maintenance model during the release.
			m.mu.Lock()
			busy := m.viewer == v
			m.mu.Unlock()
			released <- busy
		}, nil)
	}()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("deadlocked during audio shutdown")
		}
	}
	wait(ctx.Done())
	if !ctl.current.Load().Closing {
		t.Fatal("worker canceled before revocation")
	}
	select {
	case <-sink.entered:
		t.Fatal("sink closed before output worker joined")
	default:
	}
	close(workerDone)
	wait(sink.entered)
	wait(pending)
	checked := make(chan struct{})
	var status MaintenanceStatus
	var activity SessionActivitySnapshot
	go func() {
		m.mu.Lock()
		m.mergeViewerLocked(&status, &activity)
		m.mu.Unlock()
		close(checked)
	}()
	wait(checked)
	if !activity.SessionBusy {
		t.Fatal("timeout marked session idle")
	}
	select {
	case <-v.done:
		t.Fatal("announced completion before native cleanup")
	case <-released:
		t.Fatal("lease released before Done")
	default:
	}
	close(sink.done)
	wait(v.done)
	if !<-released || m.viewer != nil {
		t.Fatal("incorrect reservation release order")
	}
}
