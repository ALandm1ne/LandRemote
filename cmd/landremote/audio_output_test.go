package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestNoOutputIsNotHealthy(t *testing.T) {
	at := time.Unix(500, 0)
	route := winaudio.RouteSnapshot{Phase: winaudio.RoutePlaying, ActiveID: "device", Generation: 3}
	status := winaudio.PlayoutStatus{Bound: true, EndpointGeneration: 3, LastSubmit: at}
	for _, ms := range []int{249, 250, 251} {
		h := AudioHealth{Negotiated: true, ReceiverBound: true, RouteInitialized: true}
		h.update(at.Add(time.Duration(ms)*time.Millisecond), route, status)
		if h.PlayoutHealthy != (ms <= 250) {
			t.Fatalf("age=%dms %+v", ms, h)
		}
	}
	for _, fault := range []string{"no-output", "route-only", "new endpoint", "error", "revoking", "no receiver", "suspect"} {
		h := AudioHealth{Negotiated: true, ReceiverBound: true, RouteInitialized: true}
		r, b := route, status
		switch fault {
		case "no-output":
			r.Phase = winaudio.RouteWaiting
		case "route-only":
			b.LastSubmit = time.Time{}
		case "new endpoint":
			r.Generation++
		case "error":
			b.Failed = true
		case "revoking":
			b.Bound = false
		case "no receiver":
			h.ReceiverBound = false
		case "suspect":
			r.Suspect = true
		}
		h.update(at, r, b)
		if h.PlayoutHealthy {
			t.Fatal(fault, h)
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
	route        winaudio.RouteSnapshot
	selectDevice func(winaudio.RouteIntent) error
	changed      chan struct{}
}

func (s *fakeOutputSink) RouteChanged() <-chan struct{} { return s.changed }

func (s *fakeOutputSink) RouteSnapshot() winaudio.RouteSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.route
}

func (s *fakeOutputSink) RequestRoute(r winaudio.RouteIntent) error {
	if s.selectDevice != nil {
		if err := s.selectDevice(r); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.route = winaudio.RouteSnapshot{Seq: r.Seq, RequestedID: r.DeviceID, ActiveID: r.DeviceID, Phase: winaudio.RoutePlaying}
	s.mu.Unlock()
	return nil
}

func (s *fakeOutputSink) publish(snapshot winaudio.RouteSnapshot) {
	s.mu.Lock()
	s.route = snapshot
	s.mu.Unlock()
	select {
	case s.changed <- struct{}{}:
	default:
	}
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
	sink := &fakeOutputSink{selectDevice: func(r winaudio.RouteIntent) error {
		id := r.DeviceID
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
	if len(states) != 0 {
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
	snap := winaudio.RouteSnapshot{Seq: 1, RequestedID: "pinned", Phase: winaudio.RouteWaiting, Reason: winaudio.ReasonTargetInactive}
	sink := &fakeOutputSink{route: snap, changed: make(chan struct{}, 1)}
	sink.selectDevice = func(r winaudio.RouteIntent) error {
		t.Errorf("unexpected resend %+v", r)
		return nil
	}
	states := make(chan audioOutputState, 8)
	w := newOutputWorker(func(_ uint64, s audioOutputState) { states <- s })
	w.request(outputRequest{1, "pinned"})
	go w.run(t.Context(), sink)
	check := func(active string) {
		t.Helper()
		s := awaitOutput(t, states)
		if s.RequestedID != "pinned" || s.Fallbacks != 0 || s.ActiveID != active ||
			active == "" && s.Status != "no-output" || active != "" && s.Status != "active" {
			t.Fatal(s)
		}
	}
	check("")
	for range 2 {
		snap.ActiveID, snap.Phase, snap.Reason = "pinned", winaudio.RoutePlaying, winaudio.ReasonNone
		sink.publish(snap)
		check("pinned")
		snap.ActiveID, snap.Phase, snap.Reason = "", winaudio.RouteWaiting, winaudio.ReasonDeviceInvalidated
		sink.publish(snap)
		check("")
	}
}

func TestOutputSelectionBeforeRefreshAndRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := &fakeOutputSink{route: winaudio.RouteSnapshot{Seq: 1, ActiveID: "private-bluetooth", Phase: winaudio.RoutePlaying}}
	var requests []winaudio.RouteIntent
	sink.selectDevice = func(r winaudio.RouteIntent) error {
		requests = append(requests, r)
		if len(requests) == 1 {
			return errors.New("private-speakers")
		}
		return nil
	}
	states := make(chan audioOutputState, 8)
	w := newOutputWorker(func(_ uint64, s audioOutputState) { states <- s })
	v := &localViewer{liveMedia: &viewerMediaControls{setOutputDevice: w.request}}
	v.requestOutput(outputList{})
	go w.run(ctx, sink)
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "private-bluetooth" {
		t.Fatal(s)
	}
	v.media.AudioOutputDeviceID = new("private-speakers")
	v.requestOutput(outputList{})
	if s := awaitOutput(t, states); s.Status != "failed" || s.ActiveID != "" || strings.Contains(s.Error, "private") {
		t.Fatal(s)
	}
	v.requestOutput(outputList{Supported: true})
	if s := awaitOutput(t, states); s.Status != "active" || s.ActiveID != "private-speakers" {
		t.Fatal(s)
	}
	cancel()
	<-w.done
	if len(requests) != 2 || requests[0].Force || !requests[1].Force {
		t.Fatalf("wrong retry sequence: %+v", requests)
	}
	var logs []string
	log := audioEndpointLog(func(s string) { logs = append(logs, s) })
	log("audio %s: opened (%d Hz, %d ch)", "private-bluetooth", 48000, 2)
	log("audio render: retrying (%v)", errors.New("private-speakers"))
	log("unknown %s", "private-speakers")
	got := strings.Join(logs, " ")
	if strings.Contains(got, "private") || !strings.Contains(got, "stage=") || !strings.Contains(got, "48000 Hz, 2 ch") {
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
