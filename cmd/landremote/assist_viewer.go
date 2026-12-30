package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/assist"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

var errAssistViewerBusy = errors.New("请先关闭当前远控窗口")

// A temporary viewer occupies the same reservation as a paired viewer. It
// never acquires a paired route, peer preferences or sharing backend.
type assistViewer struct {
	model    *trayModel
	local    *localViewer
	verified chan struct{}
	control  atomic.Bool
	workers  sync.WaitGroup
}

func newAssistViewer(ctx context.Context, m *trayModel, target string, readOnly bool, cancel context.CancelFunc) (*assistViewer, error) {
	var viewport *viewportService
	var initial viewportSnapshot
	launch := m.qtLaunch
	if launch != nil {
		if !launch.parent.live() {
			return nil, errQtIdentity
		}
		if launch.enhanced {
			// An empty peer key reads the global viewport, and rejects all
			// per-device viewport saves for this temporary identity.
			viewport = newViewportService(m.o.dir, "")
			var err error
			if initial, err = viewport.readViewport(); err != nil {
				return nil, err
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewer != nil || m.pairing {
		return nil, errAssistViewerBusy
	}
	if m.maintenance || ctx.Err() != nil || m.ctx.Err() != nil {
		return nil, errUpdateMaintenanceActive
	}
	peer := "assist:" + target
	p, err := openQtViewerPipe(peer, "远程协助 · "+assist.FormatID(target), readOnly)
	if err != nil {
		return nil, err
	}
	p.session.Ephemeral = true
	p.session.ClipboardControls, p.session.AudioOutputControls = false, false
	// Negotiate v2 without advertising the paired host-update extension.
	p.session.PipeVersions = []int{1, 2}
	if launch != nil {
		p.parent = launch.parent
	}
	if viewport != nil {
		p.viewport, p.viewerCtx = viewport, ctx
		p.session.ServerPID = uint32(os.Getpid())
		p.session.ViewportState = qtViewportStateFor(initial, nil)
	}
	local := &localViewer{peer: peer, qt: p, readOnly: readOnly, cancel: cancel, done: make(chan struct{}), reveal: p.reveal}
	m.viewer = local
	m.activityChangedLocked(true)
	go p.serve(cancel)
	return &assistViewer{model: m, local: local, verified: make(chan struct{})}, nil
}

func (v *assistViewer) snapshot() qtViewerSession {
	return snapshotDesktopViewer(v.local.qt)
}

func (v *assistViewer) close() {
	v.local.cancel()
	v.workers.Wait()
	v.local.qt.finish("local_close")
	m := v.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewer == v.local {
		m.viewer = nil
		m.activityChangedLocked(false)
	}
	close(v.local.done)
}

func (v *assistViewer) connected() {
	m := v.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewer == v.local && !v.local.verified {
		v.local.verified = true
		m.activityChangedLocked(true)
		close(v.verified)
	}
}

// Read-only is terminal for this session, including a revoke during setup.
func (v *assistViewer) setControl(allow bool) {
	v.model.mu.Lock()
	defer v.model.mu.Unlock()
	v.local.readOnly = v.local.readOnly || !allow
	v.control.Store(!v.local.readOnly)
	p := v.local.qt
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updateState(func(s *qtSessionMsg) {
		s.ReadOnly = v.local.readOnly
		s.ControlAuthorized = !s.ReadOnly && s.Phase == "connected"
	})
}

func (v *assistViewer) prepare(ctx context.Context, pc *webrtc.PeerConnection, cancel context.CancelFunc) error {
	_, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		return err
	}
	var vi *viewerInput
	opened := make(chan struct{})
	if !v.local.qt.session.ReadOnly {
		dc, err := pc.CreateDataChannel(inputwire.Label, nil)
		if err != nil {
			return err
		}
		vi = newViewerInput(dc, v.control.Load)
		vi.transportEpoch = 1
		dc.OnOpen(func() { close(opened) })
		dc.OnClose(cancel)
	} else {
		close(opened)
	}
	pc.OnDataChannel(func(d *webrtc.DataChannel) { _ = d.Close() })
	tracks := make(chan *webrtc.TrackRemote, 1)
	var claimed atomic.Bool
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if !strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeH264) || !claimed.CompareAndSwap(false, true) {
			cancel()
			return
		}
		tracks <- t
	})

	v.workers.Go(func() {
		defer cancel()
		setup := time.NewTimer(sessionTimeout)
		defer setup.Stop()
		p := v.local.qt
		for _, ready := range []<-chan struct{}{v.verified, opened, p.ready} {
			select {
			case <-ctx.Done():
				return
			case <-setup.C:
				return
			case <-ready:
			}
		}
		select {
		case <-ctx.Done():
		case <-setup.C:
		case track := <-tracks:
			v.stream(ctx, pc, track, vi, cancel)
		}
	})
	return nil
}

func (v *assistViewer) stream(ctx context.Context, pc *webrtc.PeerConnection, track *webrtc.TrackRemote, vi *viewerInput, cancel context.CancelFunc) {
	p := v.local.qt
	// A single H.264 video epoch. The paired configure path also installs
	// clipboard, display, update and preference callbacks, so don't use it.
	p.mu.Lock()
	p.epoch, p.generation, p.configID = 1, 1, 1
	p.connectedAt, p.transport = time.Now(), "LAN"
	p.format = rendezvous.BaselineH264VideoFormat()
	p.updateState(func(s *qtSessionMsg) {
		s.Phase, s.ControlAuthorized = "connected", v.control.Load()
	})
	if p.version == 2 {
		f := qtJSON(qtVideoConfig, qtConfigFor(p.configID, p.epoch, p.format))
		f.target = &qtTarget{epoch: p.epoch}
		p.enqueueControl(f)
		p.enqueueControl(qtJSON(qtMsgMediaState, p.media))
	}
	p.mu.Unlock()

	var needKey atomic.Bool
	var stats videoCounters
	samples := make(chan winmedia.Sample, videoHandoffDepth)
	v.workers.Go(func() {
		defer cancel()
		stop := context.AfterFunc(ctx, func() { _ = track.SetReadDeadline(time.Now()) })
		defer stop()
		_ = readVideo(ctx, pc, track, samples, &stats, &needKey)
	})
	ctl := v.sinkControl(vi)
	ctl.RequestKey = func() { needKey.Store(true) }
	v.workers.Go(func() {
		defer cancel()
		_ = input.RunHeartbeats(ctx, func() error {
			p.mu.Lock()
			p.rtpBytes, p.rtpDropped = stats.bytes.Load(), stats.discardedRTPPackets.Load()
			p.mu.Unlock()
			if vi != nil && v.control.Load() {
				return vi.heartbeat()
			}
			return nil
		})
	})
	_ = p.runSink(ctx, true, samples, ctl, nil)
}

func (v *assistViewer) sinkControl(vi *viewerInput) winmedia.SinkControl {
	ctl := winmedia.SinkControl{Frame: func(_ []byte, shown bool, tag winmedia.FrameTag, tagged bool) error {
		if vi != nil && v.control.Load() {
			return vi.presented(shown, tag, tagged)
		}
		return nil
	}}
	if vi != nil {
		ctl.KeyboardActive = func() bool { return v.control.Load() && vi.active() }
		ctl.Cursor = vi.cursorView
		ctl.Event = func(e winmedia.ViewerEvent) error {
			if v.control.Load() && !e.SendSAS {
				return vi.event(e)
			}
			return nil
		}
		ctl.Visibility = func(shown bool) error {
			if v.control.Load() {
				return vi.visibility(shown)
			}
			return nil
		}
	}
	return ctl
}
