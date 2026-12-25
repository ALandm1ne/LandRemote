package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/winmedia"
)

func TestSessionEndSemantics(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  endReason
	}{
		{nil, endStopped}, {context.Canceled, endStopped}, {winmedia.ErrWindowClosed, endStopped},
		{fmt.Errorf("wrapped: %w", errLinkLost), endLinkLost},
		{fmt.Errorf("picker: %w", winmedia.ErrSelectionRequired), endReselect},
		{errors.New("codec failed"), endFault}, {io.EOF, endFault}, {context.DeadlineExceeded, endFault},
		{errors.New(errLinkLost.Error()), endFault},
	} {
		r := reasonFor(tc.cause)
		peer, ok := r.peerCause()
		if !ok || r != tc.want || reasonFor(peer) != tc.want {
			t.Errorf("%v -> %q -> %v (want %q)", tc.cause, r, peer, tc.want)
		}
	}
	for _, record := range []string{`{"Kind":"unknown"}`, `{"Kind":"offer"}`, `{"Kind":"disconnected","SDP":"unexpected"}`, `{"Kind":"close","Path":{}}`, ``} {
		w := newWire(context.Background(), strings.NewReader(record), io.Discard)
		if err := readVideoEnd(context.Background(), w); reasonFor(err) != endFault {
			t.Errorf("invalid end %q -> %v", record, err)
		}
	}
}

func TestOnlyVerifiedICEFailureIsRetryable(t *testing.T) {
	for _, tc := range []struct {
		state    webrtc.PeerConnectionState
		ice      webrtc.ICEConnectionState
		verified bool
		want     endReason
	}{
		{webrtc.PeerConnectionStateDisconnected, webrtc.ICEConnectionStateDisconnected, true, endLinkLost},
		{webrtc.PeerConnectionStateFailed, webrtc.ICEConnectionStateFailed, true, endLinkLost},
		{webrtc.PeerConnectionStateDisconnected, webrtc.ICEConnectionStateDisconnected, false, endFault},
		{webrtc.PeerConnectionStateFailed, webrtc.ICEConnectionStateConnected, true, endFault},
	} {
		if got := reasonFor(connectionFailure(tc.state, tc.ice, tc.verified)); got != tc.want {
			t.Errorf("%+v -> %v", tc, got)
		}
	}
}

func TestViewerCountersKeepUnits(t *testing.T) {
	var c videoCounters
	c.skippedAUs.Add(3)
	c.discardedRTPPackets.Add(11)
	if s := c.report(time.Now().Add(-time.Second)); !strings.Contains(s, "skipped-AUs=3 discarded-RTP-packets=11") {
		t.Fatal(s)
	}
}
