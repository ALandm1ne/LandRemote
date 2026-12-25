package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

func validOutputID(id string) bool {
	return len(id) <= 512 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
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
	RequestedID string `json:"requestedId"`
	ActiveID    string `json:"activeId"`
	ActiveName  string `json:"activeName"`
	Status      string `json:"status"`
	Fallbacks   uint64 `json:"fallbacks"`
	Error       string `json:"error"`
}

type outputList struct {
	Supported bool
	Devices   []audioOutput
	Error     string
}

func (list outputList) describe(s audioOutputState) audioOutputState {
	if !list.Supported {
		s.Status = "unsupported"
	} else if s.Status == "" {
		s.Status = "idle"
	}
	for _, d := range list.Devices {
		if d.ID == s.ActiveID {
			s.ActiveName = d.Name
			break
		}
	}
	return s
}

// Readers only access immutable generations, never the enumeration lock.
type outputCache struct {
	refreshMu sync.Mutex
	current   atomic.Pointer[outputList]
	enumerate func() ([]winaudio.OutputDevice, error)
}

func (c *outputCache) snapshot() outputList {
	if l := c.current.Load(); l != nil {
		return *l
	}
	return outputList{Devices: []audioOutput{}}
}

func (c *outputCache) refresh(force bool) outputList {
	// A desktop poll may race with a slow explicit refresh.
	if !force && c.current.Load() != nil {
		return c.snapshot()
	}
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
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
				l.Devices = append(l.Devices, audioOutput{d.ID, d.Name, d.IsDefault, d.Active})
			}
		}
	}
	c.current.Store(&l)
	return l
}

type outputSink interface {
	SetOutputDevice(string) error
	Telemetry() audio.TelemetrySnapshot
}

type outputRequest struct {
	seq uint64
	id  string
}

// A single consumer owns all renderer calls across transport epochs. Producers
// replace the pending request, including while a previous open is in progress.
type outputWorker struct {
	logLine func(string)
	mu      sync.Mutex
	latest  outputRequest
	wake    chan struct{}
	done    chan struct{}
	ready   atomic.Bool
	publish func(uint64, audioOutputState)
}

func newOutputWorker(publish func(uint64, audioOutputState)) *outputWorker {
	return &outputWorker{wake: make(chan struct{}, 1), done: make(chan struct{}), publish: publish}
}

func (w *outputWorker) request(r outputRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.seq < w.latest.seq {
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

func (w *outputWorker) log(message string) {
	if w.logLine != nil {
		w.logLine("audio: output " + message)
	}
}

func (w *outputWorker) run(ctx context.Context, sink outputSink) {
	defer close(w.done)
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	var last audioOutputState
	var applied outputRequest
	var startupFallbacks uint64
	var failed, fallback bool
	first := true
	for ctx.Err() == nil {
		r := w.pending()
		switching := first || r.seq != applied.seq
		if switching {
			// The renderer has already attempted the default on open.
			var err error
			if sink != nil && (!first || r.id != "") {
				w.log("switch attempt")
				err = sink.SetOutputDevice(r.id)
				if err != nil {
					w.log("switch failed " + winaudio.OutputDiagnostic(err))
				} else {
					w.log("switch succeeded")
				}
			} else if sink == nil && (!first || r.id != "") {
				w.log("switch unavailable stage=no_sink")
			}
			fallback = first && r.id != "" && errors.Is(err, winaudio.ErrOutputDeviceUnavailable)
			if fallback {
				startupFallbacks++
				w.log("fallback to default")
			}
			failed = err != nil && !fallback
			first = false
			applied = r
		}
		var t audio.TelemetrySnapshot
		if sink != nil {
			t = sink.Telemetry()
		}
		if ctx.Err() != nil {
			return
		}
		if r != w.pending() {
			continue
		}
		s := audioOutputState{RequestedID: r.id, ActiveID: t.ActiveDeviceID, Fallbacks: startupFallbacks + t.DeviceFallbacks, Status: "active"}
		if !switching && s.Fallbacks > last.Fallbacks {
			w.log("fallback to default")
			fallback = true
			failed = false
		}
		switch {
		case s.ActiveID == "":
			s.Status = "no-output"
		case failed:
			s.Status = "failed"
			s.Error = "切换失败，继续使用原设备"
		case fallback || r.id != "" && r.id != s.ActiveID:
			s.Status = "fallback"
		}
		w.ready.Store(true)
		if w.publish != nil && (switching || s != last) {
			w.publish(r.seq, s)
		}
		last = s
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-ticker.C:
		}
	}
}
