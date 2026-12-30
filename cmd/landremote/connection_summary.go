package main

import (
	"context"
	"math"

	"landremote/internal/prefs"
	"landremote/internal/rendezvous"
)

// Prefer the route that actually won negotiation over a configured profile
// which may have fallen back. Older transports only attest the ICE path.
func connectionRoute(attempt *AttemptLease, path videoPath) string {
	if attempt != nil {
		switch attempt.Kind {
		case rendezvous.PathDirectLAN:
			return "lan"
		case rendezvous.PathVirtualMesh:
			return "mesh"
		case rendezvous.PathTunnelEndpoint:
			return "direct"
		case rendezvous.PathSignalServer:
			return "signal"
		}
	}
	switch path.Transport {
	case "LAN":
		return "lan"
	case "Mesh":
		return "mesh"
	case "IPv6", "STUN":
		return "direct"
	case "TURN":
		return "signal"
	}
	return ""
}

// Only the verified outbound epoch owns this summary. Its initial write runs
// alongside the media workers. The controller samples RTT in memory and joins
// those workers before flushing, so a slow disk can't delay the first frame.
type outboundSummary struct {
	at    int64
	route string
	rttMs int
	saved peerPrefsKey
}

func (s *outboundSummary) connected(ctx context.Context, dir, peer string) {
	if dir == "" || s.at <= 0 {
		return
	}
	key, err := peerPrefsFor(dir, peer)
	if err != nil {
		return
	}
	if err := key.updatePrefs("connection", func() bool { return ctx.Err() == nil }, func(o *prefs.PeerOverride, _ prefs.Prefs) error {
		if o.LastConnectedAt > s.at {
			return context.Canceled
		}
		o.LastConnectedAt, o.LastRoute, o.LastRTTMs = s.at, s.route, 0
		return nil
	}); err == nil {
		s.saved = key
	}
}

func (s *outboundSummary) sample(ms float64) {
	// A known sub-millisecond sample must remain distinguishable from unknown.
	if ms > 0 && ms <= math.MaxInt32 {
		s.rttMs = max(1, int(math.Round(ms)))
	}
}

func (s *outboundSummary) finish() {
	if s.saved.path == "" || s.rttMs == 0 {
		return
	}
	_ = s.saved.updatePrefs("connection", nil, func(o *prefs.PeerOverride, _ prefs.Prefs) error {
		// Removing the peer or recording a newer connection wins over a late
		// teardown. Never recreate deleted settings to save a latency sample.
		if o.LastConnectedAt != s.at || o.LastRoute != s.route || o.LastRTTMs != 0 {
			return context.Canceled
		}
		o.LastRTTMs = s.rttMs
		return nil
	})
}
