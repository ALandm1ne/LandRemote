package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

// An assist grant belongs to exactly one authenticated transport. Revocation
// is terminal, even if it races setup or an ordinary-desktop capture restart.
type assistInputGate struct {
	controlAllowed atomic.Bool
	mu             sync.Mutex
	revoked        bool
	host           *input.Host
	ordinary       func() bool
	selected       bool
}

func (g *assistInputGate) Allowed() bool { return g.controlAllowed.Load() }

func (g *assistInputGate) Allow() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.revoked {
		g.controlAllowed.Store(true)
	}
}

func (g *assistInputGate) Revoke() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.controlAllowed.Store(false)
	g.revoked = true
	if g.host != nil {
		g.host.Disconnect() // synchronous ReleaseAll and lock-key restoration
		g.host = nil
	}
}

func (g *assistInputGate) bind(device input.Device, ordinary func() bool) *input.Host {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.Allowed() {
		return nil
	}
	// The Qt viewer expects the transport epoch in the high 32 bits.
	g.host = input.NewHostAt(device, nil, 1<<32)
	g.ordinary = ordinary
	return g.host
}

func (g *assistInputGate) selectCapture(rect input.Rect, owner input.CursorOwner) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.host == nil {
		return nil
	}
	if !g.ordinary() {
		g.suspendLocked()
		return winmedia.ErrOrdinaryDesktopUnavailable
	}
	g.host.SelectCapture(rect, owner)
	g.host.Grant()
	g.selected = true
	return nil
}

func (g *assistInputGate) suspendLocked() {
	if g.host != nil && g.selected {
		g.host.Revoke()
		g.selected = false
	}
}

func (g *assistInputGate) suspend() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.suspendLocked()
}

func (g *assistInputGate) needsSelection() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.host != nil && !g.selected
}

func (g *assistInputGate) eligibleLocked() bool {
	if g.host == nil || !g.selected || !g.Allowed() {
		return false
	}
	if !g.ordinary() {
		g.suspendLocked()
		return false
	}
	return true
}

func (g *assistInputGate) issue() (winmedia.FrameTag, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.eligibleLocked() {
		return winmedia.FrameTag{}, false
	}
	f, ok := g.host.IssueFrame()
	return winmedia.FrameTag(f), ok
}

func (g *assistInputGate) dispatch(m webrtc.DataChannelMessage) error {
	if m.IsString || len(m.Data) == 0 {
		return inputwire.ErrWire
	}
	switch m.Data[0] {
	case inputwire.MsgView, inputwire.MsgPresented, inputwire.MsgNotPresented,
		inputwire.MsgHeartbeat, inputwire.MsgInput, input.MsgLockKeys:
	default:
		return inputwire.ErrWire
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// Focus can arrive before the first captured frame. All device actions
	// additionally need a fresh presentation receipt checked by input.Host.
	if g.host == nil || !g.Allowed() || (!g.eligibleLocked() && m.Data[0] != inputwire.MsgView) {
		return input.ErrPaused
	}
	err := dispatchDesktopInput(g.host, true, m)
	if errors.Is(err, input.ErrDevice) {
		g.suspendLocked()
	}
	return err
}

// Headless fixtures replace capture and injection together. No bridge request
// can select a backend or provide the authoritative picture geometry.
type assistMediaHooks struct {
	source captureSource
	device input.Device
}

// Install before SetRemoteDescription. The session closes the peer before
// joining the workers so that a blocked RTCP read always wakes up.
func prepareAssistHost(parent context.Context, pc *webrtc.PeerConnection, gate *assistInputGate,
	hooks assistMediaHooks, cancel context.CancelFunc, ready <-chan struct{}) (func(), error) {
	if (hooks.source == nil) != (hooks.device == nil) {
		return nil, errors.New("incomplete assistance media fixture")
	}
	track, err := newVideoTrack()
	if err != nil {
		return nil, err
	}
	tr, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		return nil, err
	}
	tx := tr.Sender()
	ctx, stop := context.WithCancel(parent)
	context.AfterFunc(ctx, gate.Revoke)
	source := hooks.source
	mode := "sim"
	if source == nil {
		source = winmedia.SourceWithControl
		mode = "desktop"
	}
	var host *input.Host
	if gate.Allowed() {
		device := hooks.device
		ordinary := func() bool { return true }
		if device == nil {
			device = wininput.NewSendInput()
			ordinary = func() bool { return residentDesktopState() == hostOrdinaryDesktop }
		}
		host = gate.bind(device, ordinary)
	}
	var claimed atomic.Bool
	opened := make(chan *webrtc.DataChannel, 1)
	pc.OnDataChannel(func(d *webrtc.DataChannel) {
		if !orderedInput(d) || d.Protocol() != "" || !claimed.CompareAndSwap(false, true) {
			_ = d.Close()
			return
		}
		// Revocation can race the channel handshake. Let the negotiated
		// channel open without installing an input handler in that case.
		if host == nil || !gate.Allowed() {
			return
		}
		d.OnOpen(func() { opened <- d })
		d.OnClose(func() {
			if gate.Allowed() {
				gate.Revoke()
				cancel()
			}
		})
		d.OnMessage(func(m webrtc.DataChannelMessage) {
			select {
			case <-ctx.Done():
			case <-ready:
				if ctx.Err() == nil {
					_ = gate.dispatch(m)
				}
			}
		})
	})
	var workers sync.WaitGroup
	workers.Go(func() {
		select {
		case <-ctx.Done():
			return
		case <-ready: // authenticated direct ICE and DTLS
		}
		if ctx.Err() != nil {
			return
		}
		ctl := winmedia.SourceControl{
			VideoCodec:            "h264",
			MaxH264Level:          negotiatedH264Level(pc.RemoteDescription()),
			OnMediaStatus:         func(s winmedia.ActiveMediaStatus) { track.setFPS(s.EffectiveFPS) },
			HeadlessDesktop:       true,
			HostControlsAvailable: func() bool { return ctx.Err() == nil },
		}
		if host != nil && gate.Allowed() {
			ctl.Mode = viewerMode(mode)
			ctl.Selected, ctl.Suspended = gate.selectCapture, gate.suspend
			ctl.Issue, ctl.NeedsSelection = gate.issue, gate.needsSelection
			ctl.Revoked = func() bool { return !gate.Allowed() }
			workers.Go(func() {
				select {
				case <-ctx.Done():
				case d := <-opened:
					publishCursors(ctx, host, d, gate.Allowed, mode, nil, func(error) { cancel() })
				}
			})
		}
		var forceKey atomic.Bool
		forceKey.Store(true)
		workers.Go(func() {
			if enc := tx.GetParameters().Encodings; len(enc) == 1 {
				d := rtcpDemux{ssrc: uint32(enc[0].SSRC), epoch: 1, direction: rtcpToHost, forceKey: &forceKey}
				d.read(ctx, tx, &workers, nil)
			}
		})
		_ = source(ctx, "desktop", &forceKey, track.write, func(string) {}, ctl)
		gate.Revoke()
		cancel()
	})
	return func() {
		stop()
		gate.Revoke()
		workers.Wait()
	}, nil
}
