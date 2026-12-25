package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
)

// Real Windows pipe, but replace SSH stdio with an in-process byte stream. No
// network discovery, user profile changes or laptop contact in this fixture.
func localBridge(t *testing.T, ctx context.Context, ip netip.Addr) (*wire, *wire, <-chan error) {
	t.Helper()
	return localBridgeMode(t, ctx, ip, "")
}
func localBridgeMode(t *testing.T, ctx context.Context, ip netip.Addr, mode string) (*wire, *wire, <-chan error) {
	t.Helper()
	ips := videoEndpoints{Local: ip, Peer: ip, ControlMode: mode}
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	host := newWire(ctx, left, left)
	ended := make(chan error, 1)
	go func() { err := bridge(ctx, ips, right, right); right.Close(); ended <- err }()
	if _, err := expect(ctx, host, "bridge-ready"); err != nil {
		t.Fatal(err)
	}
	path, sid, err := pipeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := listenViewer(path, sid)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cancelAccept := context.AfterFunc(ctx, func() { ln.Close() })
	defer cancelAccept()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err = checkPipeClient(c, sid); err != nil {
		t.Fatal(err)
	}
	if checkPipeClient(c, "not-the-peer") == nil {
		t.Fatal("wrong client SID accepted")
	}
	view := newWire(ctx, c, c)
	m, err := expect(ctx, view, "endpoints")
	if err != nil || m.Endpoints == nil || *m.Endpoints != ips {
		t.Fatalf("bootstrap: %+v %v", m, err)
	}
	if _, err = expect(ctx, host, "viewer-ready"); err != nil {
		t.Fatal(err)
	}
	return host, view, ended
}
func TestViewerIPC(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	h, v, ended := localBridge(t, ctx, netip.IPv4Unspecified())
	if e := v.Send(signal{Kind: "connect"}); e != nil {
		t.Fatal(e)
	}
	if _, e := expect(ctx, h, "connect"); e != nil {
		t.Fatal(e)
	}
	if e := h.Send(signal{Kind: "close"}); e != nil {
		t.Fatal(e)
	}
	if _, e := expect(ctx, v, "close"); e != nil {
		t.Fatal(e)
	}
	if e := <-ended; e != nil {
		t.Fatal(e)
	}
}
func TestViewerIPCRejectsMedia(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_, v, ended := localBridge(t, ctx, netip.IPv4Unspecified())
	if e := v.Send(signal{Kind: "close", SDP: "not a negotiation record"}); e != nil {
		t.Fatal(e)
	}
	if e := <-ended; e == nil {
		t.Fatal("accepted a payload on close")
	}
}

func TestBridgePreservesTerminalReasons(t *testing.T) {
	for _, r := range []endReason{endStopped, endLinkLost, endReselect, endFault} {
		for _, fromHost := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fromHost=%v", r, fromHost), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				h, v, done := localBridge(t, ctx, netip.IPv4Unspecified())
				from, to := h, v
				if !fromHost {
					from, to = v, h
				}
				if err := from.Send(signal{Kind: string(r)}); err != nil {
					t.Fatal(err)
				}
				got := readVideoEnd(ctx, to)
				want, _ := r.peerCause()
				if !errors.Is(got, want) {
					t.Fatalf("%s fromHost=%v: %v", r, fromHost, got)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
func TestBridgeStopsWithoutViewer(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	h, c := net.Pipe()
	defer c.Close()
	w := newWire(ctx, h, h)
	done := make(chan error, 1)
	go func() { done <- bridge(ctx, videoEndpoints{}, c, c) }()
	if _, e := expect(ctx, w, "bridge-ready"); e != nil {
		t.Fatal(e)
	}
	h.Close()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("did not observe SSH EOF")
		}
	case <-ctx.Done():
		t.Fatal("orphaned SSH helper")
	}
}
