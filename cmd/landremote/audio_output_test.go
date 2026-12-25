package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

func TestAudioOutputResolution(t *testing.T) {
	ui := controllerUIConfig{AudioOutputDeviceID: "global"}
	peer := defaultPeerMediaConfig()
	if resolveAudioOutput(ui, peer) != "global" {
		t.Fatal("missing inheritance")
	}
	for _, id := range []string{"", "pinned"} {
		peer.AudioOutputDeviceID = &id
		if resolveAudioOutput(ui, peer) != id {
			t.Fatal("override ignored")
		}
	}
}

func TestAudioOutputUnsupportedPreferences(t *testing.T) {
	if winaudio.Available {
		t.Skip("stub build only")
	}
	b := desktopBridge{dir: t.TempDir()}
	defer b.Close()
	if _, err := b.handleUIPreference(desktopRequest{Op: "set-audio-output", AudioOutputDeviceID: "saved"}); err != nil {
		t.Fatal(err)
	}
	b.outputs.refresh(true)
	var reply desktopReply
	if err := b.readUI(&reply); err != nil || reply.AudioOutputsSupported || reply.AudioOutputState.Status != "unsupported" || reply.AudioOutputDeviceID != "saved" || reply.AudioOutputs == nil {
		t.Fatal("unsupported snapshot", err)
	}
}

func TestAudioOutputCache(t *testing.T) {
	calls := 0
	c := outputCache{enumerate: func() ([]winaudio.OutputDevice, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("private endpoint")
		}
		if calls == 3 {
			return nil, winaudio.ErrUnavailable
		}
		return []winaudio.OutputDevice{{ID: "a", Name: "Speakers", Active: true, IsDefault: true}}, nil
	}}
	for range 5 {
		l := c.refresh(false)
		if calls != 1 || !l.Supported || len(l.Devices) != 1 || l.describe(audioOutputState{ActiveID: "a"}).ActiveName != "Speakers" {
			t.Fatal(l)
		}
	}
	if l := c.refresh(true); len(l.Devices) != 1 || l.Error == "" || l.Error == "private endpoint" {
		t.Fatal(l)
	}
	if l := c.refresh(true); l.Supported || l.describe(audioOutputState{}).Status != "unsupported" || l.Devices == nil {
		t.Fatal(l)
	}
}

type fakeOutputSink struct {
	mu           sync.Mutex
	telemetry    audio.TelemetrySnapshot
	selectDevice func(string) error
}

func (s *fakeOutputSink) Telemetry() audio.TelemetrySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.telemetry
}
func (s *fakeOutputSink) SetOutputDevice(id string) error {
	if s.selectDevice != nil {
		if err := s.selectDevice(id); err != nil {
			return err
		}
	}
	if id == "" {
		id = "default"
	}
	s.mu.Lock()
	s.telemetry.ActiveDeviceID = id
	s.mu.Unlock()
	return nil
}

func awaitOutput(t *testing.T, ch <-chan audioOutputState) audioOutputState {
	t.Helper()
	select {
	case state := <-ch:
		return state
	case <-time.After(2 * time.Second):
		t.Fatal("no output notification")
	}
	return audioOutputState{}
}

func TestAudioOutputCoalesceAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	calls := make(chan string, 16)
	sink := &fakeOutputSink{selectDevice: func(id string) error {
		calls <- id
		if id == "A" {
			close(started)
			select {
			case <-ctx.Done():
			case <-release:
			}
		}
		return nil
	}}
	states := make(chan audioOutputState, 16)
	w := newOutputWorker(func(seq uint64, s audioOutputState) { states <- s })
	w.request(outputRequest{1, "A"})
	go w.run(ctx, sink)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("open did not start")
	}
	w.request(outputRequest{2, "B"})
	w.request(outputRequest{3, "C"})
	if w.ready.Load() {
		t.Fatal("default exposed before initial selection")
	}
	close(release)
	if s := awaitOutput(t, states); s.ActiveID != "C" || s.Status != "active" || len(calls) != 2 || <-calls != "A" || <-calls != "C" {
		t.Fatal(s)
	}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() { w.request(outputRequest{uint64(i + 4), "C"}) })
	}
	cancel()
	wg.Wait()
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("worker leaked")
	}
}

func TestAudioOutputFallbackAndRecovery(t *testing.T) {
	sink := &fakeOutputSink{selectDevice: func(id string) error {
		if id == "missing" {
			return winaudio.ErrOutputDeviceUnavailable
		}
		return nil
	}}
	sink.telemetry.ActiveDeviceID = "default"
	states := make(chan audioOutputState, 8)
	w := newOutputWorker(func(_ uint64, s audioOutputState) { states <- s })
	w.request(outputRequest{1, "missing"})
	go w.run(t.Context(), sink)
	if s := awaitOutput(t, states); s.Status != "fallback" || s.Fallbacks != 1 || s.RequestedID != "missing" {
		t.Fatal(s)
	}
	w.request(outputRequest{2, "pinned"})
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "pinned" {
		t.Fatal(s)
	}
	w.request(outputRequest{3, "missing"})
	if s := awaitOutput(t, states); s.Status != "failed" || s.ActiveID != "pinned" || s.Fallbacks != 1 {
		t.Fatal(s)
	}
	w.request(outputRequest{4, "pinned"})
	if s := awaitOutput(t, states); s.Status != "active" {
		t.Fatal(s)
	}
	sink.mu.Lock()
	sink.telemetry.ActiveDeviceID = ""
	sink.telemetry.DeviceFallbacks++
	sink.mu.Unlock()
	if s := awaitOutput(t, states); s.Status != "no-output" || s.Fallbacks != 2 {
		t.Fatal(s)
	}
	sink.mu.Lock()
	sink.telemetry.ActiveDeviceID = "default"
	sink.mu.Unlock()
	if s := awaitOutput(t, states); s.Status != "fallback" || s.RequestedID != "pinned" || s.Fallbacks != 2 {
		t.Fatal(s)
	}
	w.request(outputRequest{5, "pinned"})
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "pinned" || s.Fallbacks != 2 {
		t.Fatal(s)
	}
}

func TestOutputSelectionBeforeRefreshAndRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := &fakeOutputSink{}
	sink.telemetry.ActiveDeviceID = "private-bluetooth"
	attempts := 0
	sink.selectDevice = func(id string) error {
		attempts++
		if attempts == 1 {
			return errors.New("private-speakers")
		}
		return nil
	}
	states := make(chan audioOutputState, 8)
	w := newOutputWorker(func(_ uint64, s audioOutputState) { states <- s })
	var logs []string
	w.logLine = func(s string) { logs = append(logs, s) }
	v := &localViewer{liveMedia: &viewerMediaControls{setOutputDevice: w.request}}
	v.requestOutput(outputList{})
	go w.run(ctx, sink)
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "private-bluetooth" {
		t.Fatal(s)
	}
	v.media.AudioOutputDeviceID = new("private-speakers")
	v.requestOutput(outputList{})
	if s := awaitOutput(t, states); s.Status != "failed" || s.ActiveID != "private-bluetooth" {
		t.Fatal(s)
	}
	v.requestOutput(outputList{Supported: true})
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "private-speakers" {
		t.Fatal(s)
	}
	cancel()
	<-w.done
	log := audioEndpointLog(w.logLine)
	log("audio %s: opened (%d Hz, %d ch)", "private-bluetooth", 48000, 2)
	log("audio render: retrying (%v)", errors.New("private-speakers"))
	log("unknown %s", "private-speakers")
	got := strings.Join(logs, " ")
	if strings.Contains(got, "private") || strings.Count(got, "switch attempt") != 2 || !strings.Contains(got, "switch failed stage=") || !strings.Contains(got, "switch succeeded") || !strings.Contains(got, "48000 Hz, 2 ch") {
		t.Fatal(got)
	}
}

func TestOutputSavedBeforeBinding(t *testing.T) {
	id := "saved-speakers"
	v := &localViewer{peer: strings.Repeat("ab", 32), media: defaultPeerMediaConfig()}
	m := &trayModel{viewer: v, o: residentOptions{dir: t.TempDir()}}
	if err := m.setViewerOutput(v, &id, 7); err != nil {
		t.Fatal(err)
	}
	if v.output.Status != "idle" || v.output.RequestedID != id || v.outputRequestID != 7 {
		t.Fatal("lost early choice")
	}
	states := make(chan audioOutputState, 2)
	w := newOutputWorker(func(_ uint64, s audioOutputState) { states <- s })
	v.liveMedia = &viewerMediaControls{setOutputDevice: w.request}
	v.requestOutput(m.outputs.snapshot())
	go w.run(t.Context(), nil)
	if s := awaitOutput(t, states); s.RequestedID != id || s.Status != "no-output" {
		t.Fatal(s)
	}
}
