// P0 and P1 negotiate with one authenticated test peer, not an account or a directory.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

type endpoint struct {
	candidates *candidateSet
	Interface  string
	IP         netip.Addr
	Index      int
	PrefixLen  int
	HasGateway bool `json:"HasGateway,omitempty"`
}
type signal struct {
	Kind      string
	SDP       string          `json:",omitempty"`
	Path      *videoPath      `json:",omitempty"`
	Endpoints *videoEndpoints `json:",omitempty"`
}
type Signaling interface {
	Send(signal) error
	Receive(context.Context) (signal, error)
}
type signalingSession struct {
	Signaling
	Finish func() error
}
type readEvent struct {
	msg signal
	err error
}
type wire struct {
	out io.Writer
	in  chan readEvent
}

func newWire(ctx context.Context, r io.Reader, w io.Writer) *wire {
	s := &wire{w, make(chan readEvent, 1)}
	go func() {
		defer close(s.in)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 4096), 128<<10)
		for sc.Scan() {
			var m signal
			err := json.Unmarshal(sc.Bytes(), &m)
			select {
			case s.in <- readEvent{m, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case s.in <- readEvent{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return s
}
func (s *wire) Send(m signal) error {
	if w, ok := s.out.(interface{ SetWriteDeadline(time.Time) error }); ok && w.SetWriteDeadline(time.Now().Add(5*time.Second)) == nil {
		defer w.SetWriteDeadline(time.Time{})
	}
	return json.NewEncoder(s.out).Encode(m)
}
func (s *wire) Receive(ctx context.Context) (signal, error) {
	select {
	case <-ctx.Done():
		return signal{}, ctx.Err()
	case e, ok := <-s.in:
		if !ok {
			return signal{}, io.EOF
		}
		return e.msg, e.err
	}
}
func expect(ctx context.Context, s Signaling, kind string) (signal, error) {
	m, e := s.Receive(ctx)
	if e != nil {
		return m, fmt.Errorf("signaling (%s): %w", kind, e)
	}
	if m.Kind != kind {
		return m, fmt.Errorf("signaling: expected %s", kind)
	}
	return m, nil
}

// Reject foreign, relay, TCP and mDNS candidates before giving SDP to ICE.
func checkCandidates(sdp string, ip netip.Addr) error {
	n := 0
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		c, e := ice.UnmarshalCandidate(strings.TrimPrefix(line, "a=candidate:"))
		if e != nil {
			return errors.New("candidate: malformed SDP candidate")
		}
		valid := c.Type() == ice.CandidateTypeHost && c.NetworkType() == ice.NetworkTypeUDP4 && c.Address() == ip.String() && c.Port() > 0 && c.Port() <= 65535
		if !valid {
			return errors.New("candidate: outside selected UDP4 host interface")
		}
		n++
	}
	if n == 0 {
		return errors.New("candidate: no eligible candidate")
	}
	return nil
}
func negotiate(ctx context.Context, s Signaling, p *webrtc.PeerConnection, controller bool, local, remote netip.Addr) error {
	send := func(kind string, d webrtc.SessionDescription, e error) error {
		if e != nil {
			return e
		}
		done := webrtc.GatheringCompletePromise(p)
		if e = p.SetLocalDescription(d); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("signaling: ICE gathering: %w", ctx.Err())
		case <-done:
		}
		full := p.LocalDescription()
		if full == nil {
			return errors.New("signaling: missing local description")
		}
		if e = checkCandidates(full.SDP, local); e != nil {
			return e
		}
		return s.Send(signal{Kind: kind, SDP: full.SDP})
	}
	recv := func(kind string, t webrtc.SDPType) error {
		m, e := expect(ctx, s, kind)
		if e != nil {
			return e
		}
		if e = checkCandidates(m.SDP, remote); e != nil {
			return e
		}
		return p.SetRemoteDescription(webrtc.SessionDescription{Type: t, SDP: m.SDP})
	}
	if controller {
		if e := s.Send(signal{Kind: "connect"}); e != nil {
			return e
		}
		d, e := p.CreateOffer(nil)
		if e = send("offer", d, e); e != nil {
			return e
		}
		return recv("answer", webrtc.SDPTypeAnswer)
	}
	if _, e := expect(ctx, s, "connect"); e != nil {
		return e
	}
	if e := recv("offer", webrtc.SDPTypeOffer); e != nil {
		return e
	}
	d, e := p.CreateAnswer(nil)
	return send("answer", d, e)
}
