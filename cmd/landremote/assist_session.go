package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/assist"
	"landremote/internal/rendezvous"
)

type assistOffer struct {
	SDP      string `json:"sdp"`
	ReadOnly bool   `json:"readOnly"`
}

// Exchange complete SDP inside the authenticated channel. No trickle
// candidates, subsequent offers or additional media sections are accepted.
func assistLocalSDP(ctx context.Context, pc *webrtc.PeerConnection, eps []endpoint, offer bool) (string, error) {
	var desc webrtc.SessionDescription
	var err error
	if offer {
		desc, err = pc.CreateOffer(nil)
	} else {
		desc, err = pc.CreateAnswer(nil)
	}
	if err != nil {
		return "", err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err = pc.SetLocalDescription(desc); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
	}
	sdp := pc.LocalDescription().SDP
	return sdp, checkAssistSDP(eps, sdp, true)
}

func assistRemoteSDP(pc *webrtc.PeerConnection, eps []endpoint, sdp string, offer, readOnly bool) error {
	typ, direction := webrtc.SDPTypeAnswer, "sendonly"
	if offer {
		typ, direction = webrtc.SDPTypeOffer, "recvonly"
	}
	desc := webrtc.SessionDescription{Type: typ, SDP: sdp}
	parsed, err := desc.Unmarshal()
	if err != nil {
		return err
	}
	video, data := 0, 0
	for _, m := range parsed.MediaDescriptions {
		switch m.MediaName.Media {
		case "video":
			video++
		case "application":
			data++
		default:
			return assist.ErrProtocol
		}
	}
	if video != 1 || data > 1 || (data == 0) != readOnly {
		return assist.ErrProtocol
	}
	if err := verifyVideoSDP(nil, rendezvous.SDPPayload{SDP: sdp}, direction); err != nil {
		return err
	}
	if err := checkAssistSDP(eps, sdp, false); err != nil {
		return err
	}
	return pc.SetRemoteDescription(desc)
}

func readAssistFrame(ctx context.Context, c *assist.Channel, want byte) ([]byte, error) {
	f, err := c.ReadFrame(ctx)
	if err != nil {
		return nil, err
	}
	if f.Type != want {
		return nil, assist.ErrProtocol
	}
	return f.Payload, nil
}

func assistExchangeOffer(ctx context.Context, c *assist.Channel, pc *webrtc.PeerConnection, eps []endpoint, v *assistViewer, readOnly bool) error {
	sdp, err := assistLocalSDP(ctx, pc, eps, true)
	if err != nil {
		return err
	}
	body, err := json.Marshal(assistOffer{SDP: sdp, ReadOnly: readOnly})
	if err != nil {
		return err
	}
	if err := c.WriteFrame(ctx, assist.FrameOffer, body); err != nil {
		return err
	}
	answer, err := readAssistFrame(ctx, c, assist.FrameAnswer)
	if err != nil {
		return err
	}
	if err := assistRemoteSDP(pc, eps, string(answer), false, readOnly); err != nil {
		return err
	}
	policy, err := readAssistFrame(ctx, c, assist.FrameControlPolicy)
	if err != nil {
		return err
	}
	if readOnly && policy[0] != 0 {
		return assist.ErrProtocol
	}
	v.setControl(policy[0] == 1)
	return nil
}

func assistExchangeAnswer(ctx context.Context, c *assist.Channel, pc *webrtc.PeerConnection, eps []endpoint, in *assistInbound, offer assistOffer) error {
	if err := assistRemoteSDP(pc, eps, offer.SDP, true, offer.ReadOnly); err != nil {
		return err
	}
	sdp, err := assistLocalSDP(ctx, pc, eps, false)
	if err != nil {
		return err
	}
	if err := c.WriteFrame(ctx, assist.FrameAnswer, []byte(sdp)); err != nil {
		return err
	}
	var mode byte
	if in.gate.Allowed() {
		mode = 1
	}
	return c.WriteFrame(ctx, assist.FrameControlPolicy, []byte{mode})
}

func (a *assistRuntime) runAssistSession(parent context.Context, signal assistSignal, c *assist.Channel, in *assistInbound, v *assistViewer, readOnly bool) error {
	if err := a.authorizeAssist(c, in != nil); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	mediaCtx, cancelMedia := context.WithCancel(ctx)
	defer cancelMedia()
	var peerDropOnce sync.Once
	onPeerDrop := func() {
		cancelMedia()
		peerDropOnce.Do(func() {
			// Give a clean remote FrameBye a brief window to arrive over WSS
			// before treating a WebRTC disconnect as a transport error.
			time.AfterFunc(250*time.Millisecond, cancel)
		})
	}
	setup, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	var offer assistOffer
	if in != nil {
		raw, err := readAssistFrame(setup, c, assist.FrameOffer)
		if err != nil {
			return err
		}
		fields, err := qtFields(raw, "sdp", "readOnly")
		if err != nil || len(fields) != 2 || decodeQtJSON(raw, &offer) != nil {
			return assist.ErrProtocol
		}
		if !offer.ReadOnly {
			in.gate.Allow()
		}
	}
	endpoints := signal.endpoints
	if a.endpoints != nil {
		endpoints = a.endpoints
	}
	eps, err := endpoints(setup)
	if err != nil {
		return err
	}
	opts, err := newVideoAPIOptionsForCodec("h264")
	if err != nil {
		return err
	}
	pc, closePeer, err := assistPeer(eps, opts...)
	if err != nil {
		return err
	}
	var cleanup func()
	defer func() {
		if in != nil {
			in.gate.Revoke()
		}
		bye, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_ = c.WriteFrame(bye, assist.FrameBye, []byte{0})
		stop()
		cancelMedia()
		cancel()
		closePeer()
		if cleanup != nil {
			cleanup()
		}
	}()

	connected := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			select {
			case connected <- struct{}{}:
			default:
			}
		case webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected:
			onPeerDrop()
		}
	})
	ready := make(chan struct{})
	if in != nil {
		cleanup, err = prepareAssistHost(mediaCtx, pc, &in.gate, a.media, onPeerDrop, ready)
		if err == nil {
			err = assistExchangeAnswer(setup, c, pc, eps, in, offer)
		}
	} else {
		err = v.prepare(mediaCtx, pc, onPeerDrop)
		if err == nil {
			err = assistExchangeOffer(setup, c, pc, eps, v, readOnly)
		}
	}
	if err != nil {
		return err
	}
	select {
	case <-setup.Done():
		return setup.Err()
	case <-connected:
	}
	if err := verifyAssistPath(pc, eps); err != nil {
		return err
	}
	if err := c.WriteFrame(setup, assist.FrameReady, nil); err != nil {
		return err
	}
	if _, err := readAssistFrame(setup, c, assist.FrameReady); err != nil {
		return err
	}
	stop()
	a.mu.Lock()
	if ctx.Err() != nil {
		a.mu.Unlock()
		return ctx.Err()
	}
	if in != nil {
		a.state.HostPhase = "active"
	} else {
		a.state.OutboundPhase = "connected"
	}
	a.mu.Unlock()
	if v != nil {
		v.connected()
	}
	close(ready)
	return watchAssist(ctx, c, in, v)
}

// Keep both directions live even during a static desktop. Cancellation of
// an interrupted ReadFrame is fatal, so one reader owns the entire stream.
func watchAssist(parent context.Context, c *assist.Channel, in *assistInbound, v *assistViewer) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if in != nil {
		done := make(chan struct{})
		defer func() { cancel(); <-done }()
		go func() {
			defer close(done)
			defer cancel()
			tick := time.NewTicker(8 * time.Second)
			defer tick.Stop()
			for {
				var typ byte
				var payload []byte
				select {
				case <-ctx.Done():
					return
				case <-in.revoked:
					typ, payload = assist.FrameControlPolicy, []byte{0}
				case t := <-tick.C:
					typ, payload = assist.FrameHeartbeat, binary.BigEndian.AppendUint64(nil, uint64(t.UnixNano()))
				}
				write, stop := context.WithTimeout(ctx, 2*time.Second)
				err := c.WriteFrame(write, typ, payload)
				stop()
				if err != nil {
					return
				}
			}
		}()
	}
	for {
		read, stop := context.WithTimeout(ctx, 24*time.Second)
		f, err := c.ReadFrame(read)
		stop()
		if err != nil {
			return err
		}
		switch {
		case f.Type == assist.FrameBye:
			return nil
		case v != nil && f.Type == assist.FrameControlPolicy && f.Payload[0] == 0:
			v.setControl(false)
		case v != nil && f.Type == assist.FrameHeartbeat:
			write, stop := context.WithTimeout(ctx, 2*time.Second)
			err := c.WriteFrame(write, assist.FrameHeartbeatAck, f.Payload)
			stop()
			if err != nil {
				return err
			}
		case in != nil && f.Type == assist.FrameHeartbeatAck:
		default:
			return assist.ErrProtocol
		}
	}
}
