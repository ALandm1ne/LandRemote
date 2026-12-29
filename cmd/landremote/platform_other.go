//go:build !windows && !darwin

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/webrtc/v4"
)

// The traditional CLI references Windows-only Qt IPC and adapter binding.
// Unsupported platforms must fail closed before opening a listener or
// creating an ICE peer with an unverified route.
var (
	errQtIdentity = errors.New("Windows viewer unavailable")
	errNoTURN     = errors.New("candidate: relay_only requires a usable TURN server")
)

const viewerWait = 2 * time.Minute

type qtViewerIdentity struct{}

func pinQtParent() (*qtViewerIdentity, error)                            { return nil, errQtIdentity }
func (*qtViewerIdentity) close()                                         {}
func (*qtViewerIdentity) live() bool                                     { return false }
func (*qtViewerIdentity) verifyClient(net.Conn) bool                     { return false }
func qtViewerLogonSID() (string, error)                                  { return "", errQtIdentity }
func listenViewer(string, string) (net.Listener, error)                  { return nil, errQtIdentity }
func interactiveView(context.Context, uint32) error                      { return errQtIdentity }
func bridge(context.Context, videoEndpoints, io.Reader, io.Writer) error { return errQtIdentity }

func physical(context.Context) ([]endpoint, error)    { return nil, ErrEgressUnverified }



func dialLAN(context.Context, endpoint, netip.AddrPort) (net.Conn, error) {
	return nil, ErrEgressUnverified
}


type iceNet struct {
	transport.Net
	servers []webrtc.ICEServer
}

func newICENet(*candidateSet) (*iceNet, error) { return nil, ErrEgressUnverified }
func (*candidateSet) listenUDP(uint16, map[netip.AddrPort]bool, bool) (transport.UDPConn, error) {
	return nil, ErrEgressUnverified
}
