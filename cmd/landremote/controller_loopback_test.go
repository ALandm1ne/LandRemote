package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// Simulated address changes and deployment, but real Pion ICE, SCTP, and
// application receipts. The synthetic private hints are never dialed.
func TestP0ReconnectAfterVerifiedUDPLoss(t *testing.T) {
	ep := loopEndpoint(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	want := []netip.Addr{netip.MustParseAddr("192.168.42.7"), netip.MustParseAddr("172.20.41.8")}
	var prepared []netip.Addr
	var first error
	var second result
	b := controllerBootstrap{
		address: manualControllerAddress("", strings.NewReader(want[0].String()+"\n"+want[1].String()), io.Discard),
		prepare: func(_ context.Context, hint netip.Addr) (preparedAttempt, error) {
			prepared = append(prepared, hint)
			return preparedAttempt{release: func() {}, start: func(ctx context.Context) error {
				if len(prepared) == 1 {
					_, first = dataLoopbackAttempt(ctx, ep, func(udp *net.UDPConn, _ net.Conn) error { return udp.Close() })
					return first
				}
				var err error
				second, err = dataLoopbackAttempt(ctx, ep, nil)
				return err
			}}, nil
		},
	}
	if err := b.run(ctx, ep.IP, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(first, errLinkLost) || !reflect.DeepEqual(prepared, want) || !matches(second.Host, second.Controller) {
		t.Fatalf("first exit=%v, preparations=%d, second verified=%v", first, len(prepared), second.Host.Verified)
	}
}

func TestP0SignalingEOFDuringDataIsNotRetryable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, err := dataLoopbackAttempt(ctx, loopEndpoint(t), func(_ *net.UDPConn, signaling net.Conn) error { return signaling.Close() })
	if !errors.Is(err, io.EOF) || reasonFor(err) != endFault {
		t.Fatalf("lost signaling: %v", err)
	}
}

// Deliver host close with the SDP answer, before its last receipt can arrive.
// Gate the controller's acknowledgment *write* on the host's actual close:
// the controller must stay alive while its own SCTP receipt is still in flight.
type reorderP0Close struct {
	Signaling
	ctx                context.Context
	hostRequestedClose chan struct{}
}

func (s reorderP0Close) Send(m signal) error {
	switch m.Kind {
	case "close": // sent by the real host only after verifying both receipts
		close(s.hostRequestedClose)
		return nil // already delivered with the answer
	case "closed":
		select {
		case <-s.hostRequestedClose:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	if err := s.Signaling.Send(m); err != nil || m.Kind != "answer" {
		return err
	}
	return s.Signaling.Send(signal{Kind: "close"})
}

func TestP0BufferedCloseWithValidReceipts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	requested := make(chan struct{})
	host := reorderP0Close{newWire(ctx, a, a), ctx, requested}
	controller := reorderP0Close{newWire(ctx, b, b), ctx, requested}
	done := make(chan error, 1)
	go func() {
		_, err := runPeer(ctx, host, false, ep, ep.IP)
		done <- err
	}()
	r, err := runPeer(ctx, controller, true, ep, ep.IP)
	if hostErr := <-done; hostErr != nil || err != nil || !matches(r.Host, r.Controller) {
		t.Fatalf("early close with receipts: host=%v controller=%v", hostErr, err)
	}
}

// Signaling and SCTP can complete in a different order. A host close may
// arrive first, but it is not a data receipt. If signaling then ends, do not
// claim success, wait for the attempt timeout, or retry a healthy UDP path.
func TestP0BufferedCloseFollowedByEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	pc, release, err := lanPeer(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	pc.OnDataChannel(func(*webrtc.DataChannel) {}) // Accept SCTP, but send no data receipts.
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	host, controller := newWire(ctx, a, a), newWire(ctx, b, b)
	done := make(chan error, 1)
	go func() {
		err := negotiate(ctx, host, pc, false, ep.IP, ep.IP)
		if err == nil {
			err = host.Send(signal{Kind: "close"})
		}
		a.Close()
		done <- err
	}()
	r, err := runPeer(ctx, controller, true, ep, ep.IP)
	if hostErr := <-done; hostErr != nil {
		t.Fatal(hostErr)
	}
	if !errors.Is(err, io.EOF) || reasonFor(err) != endFault || r.Controller.Verified {
		t.Fatalf("close without data receipts: verified=%v, err=%v", r.Controller.Verified, err)
	}
}

type probeInterruption func(*net.UDPConn, net.Conn) error

func dataLoopbackAttempt(parent context.Context, ep endpoint, interrupt probeInterruption) (result, error) {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	host, controller := newWire(ctx, a, a), newWire(ctx, b, b)
	done := make(chan error, 1)
	go func() {
		if interrupt != nil {
			done <- interruptAfterProbe(ctx, controller, ep, b, interrupt)
			return
		}
		_, err := runPeer(ctx, controller, true, ep, ep.IP)
		done <- err
	}()
	r, err := runPeer(ctx, host, false, ep, ep.IP)
	stop()
	if peerErr := <-done; peerErr != nil {
		return result{}, peerErr
	}
	return r, err
}

// Interrupt exactly one path in the fixture after the host has received OnOpen,
// checked its selected path and sent a probe. Keep the other path alive.
func interruptAfterProbe(ctx context.Context, s Signaling, ep endpoint, signaling net.Conn, interrupt probeInterruption) error {
	conn, err := listenLAN(ep)
	if err != nil {
		return err
	}
	pc, release, err := peerOnBoundSocket(ep, conn)
	if err != nil {
		return err
	}
	defer release()
	dc, err := pc.CreateDataChannel(label, nil)
	if err != nil {
		return err
	}
	probe := make(chan struct{}, 1)
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		if len(m.Data) == 1+payloadSize && m.Data[0] == 1 {
			select {
			case probe <- struct{}{}:
			default:
			}
		}
	})
	if err := negotiate(ctx, s, pc, true, ep.IP, ep.IP); err != nil {
		return err
	}
	select {
	case <-probe:
		if err := interrupt(conn, signaling); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
