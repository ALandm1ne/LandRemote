package controller

import (
	"context"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/inputwire"
	"landremote/internal/media"
)

type inputPeer struct {
	*videoPeer
	displayControl  *displayControl
	transferControl *transferControl
	dc              *webrtc.DataChannel
	opened          chan struct{}
	guards          chan inputwire.MobileGuard
	leases          chan media.SourceLease
}

func openInput(v *videoPeer) (*inputPeer, error) {
	d, err := v.pc.CreateDataChannel(inputwire.Label, nil)
	if err != nil {
		return nil, err
	}
	p := &inputPeer{videoPeer: v, dc: d, opened: make(chan struct{}), guards: make(chan inputwire.MobileGuard, 16), leases: make(chan media.SourceLease, 8)}
	v.pc.OnDataChannel(func(*webrtc.DataChannel) { v.stop() })
	d.OnOpen(func() { close(p.opened) })
	d.OnClose(v.stop)
	d.OnError(func(error) { v.stop() })
	d.OnMessage(func(msg webrtc.DataChannelMessage) {
		b := msg.Data
		if msg.IsString || len(b) == 0 {
			v.stop()
			return
		}
		// B1 publishes cursor metadata on the input channel. It conveys no authority.
		if b[0] >= inputwire.MsgCursorPolicy && b[0] <= inputwire.MsgCursorClear && len(b) <= 27+inputwire.MaxCursorPayload {
			return
		}
		m, err := inputwire.DecodeMobileGuard(false, b, inputwire.HostToController)
		if err != nil {
			v.stop()
			return
		}
		select {
		case p.guards <- m:
		default:
			v.stop()
		}
	})
	return p, nil
}

func (p *inputPeer) WaitInput(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.stopped:
		return clientcore.ErrClosed
	case <-p.opened:
		if !p.InputBound() {
			return inputwire.ErrRoute
		}
		return nil
	}
}

func (p *inputPeer) InputBound() bool {
	return p.channelBound(p.dc, inputwire.Label)
}

func (p *inputPeer) channelBound(d *webrtc.DataChannel, label string) bool {
	select {
	case <-p.stopped:
		return false
	default:
	}
	return d != nil && d.Label() == label && d.Protocol() == "" && !d.Negotiated() && d.Ordered() &&
		d.MaxRetransmits() == nil && d.MaxPacketLifeTime() == nil && d.ReadyState() == webrtc.DataChannelStateOpen &&
		d.Transport() != nil && d.Transport() == p.pc.SCTP() && d.Transport().Transport() == p.dtls && p.dtls.State() == webrtc.DTLSTransportStateConnected
}

func (p *inputPeer) SendInput(b []byte) error {
	if !p.InputBound() || p.dc.BufferedAmount() > 4096 {
		return inputwire.ErrRoute
	}
	return p.dc.Send(b)
}
func (p *inputPeer) Guards() <-chan inputwire.MobileGuard { return p.guards }
func (p *inputPeer) Leases() <-chan media.SourceLease     { return p.leases }
func (p *inputPeer) Probe(q media.SourceLease) error {
	t := p.track.Load()
	if t == nil || !p.InputBound() {
		return inputwire.ErrRoute
	}
	b, err := media.EncodeSourceLease(q)
	if err != nil {
		return err
	}
	return p.pc.WriteRTCP([]rtcp.Packet{&rtcp.ApplicationDefined{Name: "LRLQ", SSRC: uint32(t.SSRC()), Data: b}})
}

func (p *inputPeer) handleLease(a *rtcp.ApplicationDefined) bool {
	t := p.track.Load()
	if t == nil {
		return false
	}
	l, err := media.DecodeSourceLease(a.Data)
	if err != nil || a.SubType != 0 || a.SSRC != uint32(t.SSRC()) || l.State == media.LeaseQuery {
		return false
	}
	select {
	case p.leases <- l:
		return true
	default:
		return false
	}
}
