package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/pion/webrtc/v4"
	"landremote/internal/winmedia"
)

// These are the only payload-free terminal records on a P1 signaling link.
// Keep local diagnostics (including HRESULTs) local. Neither an address nor a
// session outcome authorizes capturing a target on a subsequent connection.
type endReason string

const (
	endStopped  endReason = "close"
	endLinkLost endReason = "disconnected"
	endReselect endReason = "selection-required"
	endFault    endReason = "failed"
)

var errLinkLost = errors.New("verified LAN path disconnected")
var errPeerVideoFailed = errors.New("peer ended video (failed)")

func reasonFor(err error) endReason {
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, winmedia.ErrWindowClosed):
		return endStopped
	case errors.Is(err, winmedia.ErrSelectionRequired):
		return endReselect
	case errors.Is(err, errLinkLost):
		return endLinkLost
	default:
		return endFault
	}
}

// Both the bridge allowlist and the endpoints use this vocabulary. Unknown
// kinds and unexpected records must not be accepted as a clean stop or retry.
func (r endReason) peerCause() (error, bool) {
	switch r {
	case endStopped:
		return nil, true
	case endLinkLost:
		return errLinkLost, true
	case endReselect:
		return winmedia.ErrSelectionRequired, true
	case endFault:
		return errPeerVideoFailed, true
	default:
		return nil, false
	}
}

func readVideoEnd(ctx context.Context, s Signaling) error {
	m, err := s.Receive(ctx)
	if err != nil {
		return err // EOF is not evidence of a retryable ICE disconnect.
	}
	cause, ok := endReason(m.Kind).peerCause()
	if !ok || m.SDP != "" || m.Endpoints != nil || m.Path != nil {
		return errors.New("unexpected video termination record")
	}
	return cause
}

// Failed may also mean DTLS failure. Only positive ICE evidence on an already
// established, checked path is eligible for the data-only retry policy.
func connectionFailure(state webrtc.PeerConnectionState, ice webrtc.ICEConnectionState, verified bool) error {
	if state != webrtc.PeerConnectionStateDisconnected && state != webrtc.PeerConnectionStateFailed {
		return nil
	}
	if verified && (ice == webrtc.ICEConnectionStateDisconnected || ice == webrtc.ICEConnectionStateFailed) {
		return fmt.Errorf("%w (ICE %s)", errLinkLost, ice)
	}
	return fmt.Errorf("media connection %s", state)
}
