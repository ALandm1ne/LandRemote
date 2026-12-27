package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"landremote/internal/winaudio"
)

// Health is sampled on demand. Route readiness alone can outlive a stalled
// endpoint, and a healthy muted endpoint may have submitted only silence.
type AudioHealth struct {
	Negotiated, ReceiverBound, RouteInitialized bool
	EndpointActive, PlayoutHealthy              bool
	EndpointGeneration                          uint64
	LastSubmit                                  time.Time
}

func (p *pairedPlayout) AudioHealth(now time.Time) AudioHealth {
	p.mu.Lock()
	epoch, negotiated := p.epoch, p.negotiated
	p.mu.Unlock()
	a := p.control.current.Load()
	h := AudioHealth{Negotiated: negotiated && epoch != 0 && a.MediaEpoch == epoch && !a.Closing}
	if p.sink == nil {
		return h
	}
	r := p.sink.RouteSnapshot()
	b := p.sink.PlayoutStatus()
	h.ReceiverBound = h.Negotiated && a.MediaAllowed && b.Bound && b.Epoch == epoch && b.Generation == epoch
	h.RouteInitialized = a.PreferenceVerified && r.Seq == a.RouteSeq && r.RequestedID == a.RequestedID && r.Phase != winaudio.RouteClosed
	h.update(now, r, b)
	if !a.SessionAllowed || a.Revision != r.AppliedRevision || p.control.current.Load() != a {
		h.PlayoutHealthy = false
	}
	return h
}

func (h *AudioHealth) update(now time.Time, r winaudio.RouteSnapshot, b winaudio.PlayoutStatus) {
	h.EndpointGeneration = r.Generation
	h.EndpointActive = r.Phase == winaudio.RoutePlaying && r.ActiveID != "" &&
		(r.RequestedID == "" || r.ActiveID == r.RequestedID) && r.Generation != 0
	h.LastSubmit = time.Time{}
	if b.EndpointGeneration == r.Generation && h.EndpointActive && b.Bound {
		h.LastSubmit = b.LastSubmit
	}
	age := now.Sub(h.LastSubmit)
	h.PlayoutHealthy = h.Negotiated && h.ReceiverBound && h.RouteInitialized && h.EndpointActive &&
		!b.Failed && !r.Suspect && r.Reason == winaudio.ReasonNone &&
		!h.LastSubmit.IsZero() && age >= 0 && age <= 250*time.Millisecond
}

func validOutputID(id string) bool {
	return len(id) <= 512 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func outputDisplayName(name string) string {
	name = strings.ToValidUTF8(name, "�")
	if len(name) <= 128 {
		return name
	}
	end := 128
	for !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end]
}

func resolveAudioOutput(ui controllerUIConfig, peer peerMediaConfig) string {
	if peer.AudioOutputDeviceID != nil {
		return *peer.AudioOutputDeviceID
	}
	return ui.AudioOutputDeviceID
}

type audioOutput struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"isDefault"`
	Active    bool   `json:"active"`
}

type audioOutputState struct {
	RequestedID   string `json:"requestedId"`
	ActiveID      string `json:"activeId"`
	ActiveName    string `json:"activeName"`
	Status        string `json:"status"`
	Fallbacks     uint64 `json:"fallbacks"`
	Error         string `json:"error"`
	waitingPinned bool
}

type outputList struct {
	Supported bool
	Devices   []audioOutput
	Error     string
}

func (list outputList) describe(s audioOutputState) audioOutputState {
	if !list.Supported {
		s.Status = "unsupported"
		return s
	}
	// Keep render-owner phases private. Both desktop and viewer project
	// the same requested endpoint independently of the active endpoint.
	switch s.Status {
	case "active":
		s.Status = "playing"
	case "switching":
		s.Status = "recovering"
	case "failed":
		s.Status = "unavailable"
	case "no-output":
		s.Status = "unavailable"
		if s.waitingPinned {
			s.Status = "waiting_pinned"
		}
	case "", "idle":
		s.Status = "follow_default"
		if s.RequestedID != "" {
			s.Status = "unavailable"
		}
	}
	for _, d := range list.Devices {
		if d.ID == s.ActiveID {
			s.ActiveName = outputDisplayName(d.Name)
			break
		}
	}
	return s
}

// Readers only access immutable generations. A stuck enumerator occupies
// one worker and cannot accumulate queued refreshes or block a reader.
type outputCache struct {
	refreshing atomic.Bool
	current    atomic.Pointer[outputList]
	enumerate  func() ([]winaudio.OutputDevice, error)
}

func (c *outputCache) snapshot() outputList {
	if l := c.current.Load(); l != nil {
		return *l
	}
	// An unknown catalog must not disable a saved or manual route.
	return outputList{Supported: true, Devices: []audioOutput{}}
}

func (c *outputCache) schedule(force bool, notify func()) {
	if !force && c.current.Load() != nil || !c.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.refreshing.Store(false)
		c.refresh(force)
		if notify != nil {
			notify()
		}
	}()
}

func (c *outputCache) refresh(force bool) outputList {
	if !force && c.current.Load() != nil {
		return c.snapshot()
	}
	enumerate := c.enumerate
	if enumerate == nil {
		enumerate = winaudio.ListOutputDevices
	}
	devices, err := enumerate()
	l := outputList{Supported: !errors.Is(err, winaudio.ErrUnavailable), Devices: []audioOutput{}}
	if err != nil && l.Supported {
		l.Devices = c.snapshot().Devices
		l.Error = "无法刷新播放设备，请重试"
	} else if err == nil {
		for _, d := range devices {
			if d.ID != "" && validOutputID(d.ID) {
				l.Devices = append(l.Devices, audioOutput{d.ID, outputDisplayName(d.Name), d.IsDefault, d.Active})
			}
		}
	}
	c.current.Store(&l)
	return l
}

type outputSink interface {
	RequestRoute(winaudio.RouteIntent) error
	RouteChanged() <-chan struct{}
	RouteSnapshot() winaudio.RouteSnapshot
}

type outputRequest struct {
	seq uint64
	id  string
}

// The submitting goroutine fences the old revision immediately. This worker
// serializes coalesced requests and consumes immutable route snapshots.
type outputWorker struct {
	control *audioControl
	mu      sync.Mutex
	latest  outputRequest
	wake    chan struct{}
	done    chan struct{}
	publish func(uint64, audioOutputState)
}

func newOutputWorker(publish func(uint64, audioOutputState)) *outputWorker {
	return &outputWorker{wake: make(chan struct{}, 1), done: make(chan struct{}), publish: publish}
}

func (w *outputWorker) request(r outputRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.seq <= w.latest.seq || w.control != nil && !w.control.route(r) {
		return
	}
	w.latest = r
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *outputWorker) pending() outputRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.latest
}

func describeRoute(r outputRequest, snapshot winaudio.RouteSnapshot) audioOutputState {
	s := audioOutputState{RequestedID: r.id, Fallbacks: snapshot.Fallbacks, Status: "no-output"}
	switch snapshot.Phase {
	case winaudio.RoutePlaying:
		if snapshot.ActiveID != "" && (r.id == "" || r.id == snapshot.ActiveID) {
			s.ActiveID, s.Status = snapshot.ActiveID, "active"
		}
	case winaudio.RouteFailed:
		s.Status, s.Error = "failed", "播放设备暂不可用，请重试"
	case winaudio.RouteWaiting:
		switch snapshot.Reason {
		case winaudio.ReasonTargetMissing, winaudio.ReasonTargetInactive, winaudio.ReasonDeviceInvalidated:
			// A pinned endpoint stays silent until the same ID returns.
			s.waitingPinned = r.id != ""
		default:
			s.Status = "recovering"
		}
	case winaudio.RouteResolving, winaudio.RouteOpening, winaudio.RoutePriming:
		s.Status = "switching"
	}
	return s
}

func (w *outputWorker) run(ctx context.Context, sink outputSink) {
	defer close(w.done)
	var changed <-chan struct{}
	var sent, reported uint64
	var last audioOutputState
	var previousID string
	if sink != nil {
		changed = sink.RouteChanged()
		initial := sink.RouteSnapshot()
		sent, previousID = initial.Seq, initial.RequestedID
	}
	for ctx.Err() == nil {
		r := w.pending()
		var snap winaudio.RouteSnapshot
		if sink != nil {
			if r.seq > sent {
				err := sink.RequestRoute(winaudio.RouteIntent{Seq: r.seq, DeviceID: r.id, Force: sent != 0 && r.id == previousID})
				sent, previousID = r.seq, r.id
				if err != nil && !errors.Is(err, winaudio.ErrStaleRoute) {
					snap = winaudio.RouteSnapshot{Seq: r.seq, RequestedID: r.id, Phase: winaudio.RouteFailed}
				}
			}
			if snap.Seq == 0 {
				snap = sink.RouteSnapshot()
			}
			if w.control != nil {
				w.control.acknowledgeMute(snap.AppliedRevision)
			}
		}
		if ctx.Err() != nil {
			return
		}
		if r != w.pending() {
			continue
		}
		// A route wakeup is only a hint. Never label a superseded device as
		// the active endpoint of a newer selection.
		if sink == nil || snap.Seq == r.seq && snap.RequestedID == r.id {
			s := describeRoute(r, snap)
			if w.publish != nil && (reported != r.seq || s != last) {
				w.publish(r.seq, s)
			}
			reported, last = r.seq, s
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case _, ok := <-changed:
			if !ok {
				return
			}
		}
	}
}
