package main

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"landremote/internal/rendezvous"
)

const statusJSONVersion = 1

// Activity belongs to this resident. A remote peer may be busy with someone else.
var localSessions atomic.Int32

type sessionActivity uint8

const (
	sessionUnknown sessionActivity = iota
	sessionIdle
	sessionActive
	sessionPipeDenied // inconclusive without an exclusive session lease
)

var errStatusIncomplete = errors.New("status deadline: some peers are unconfirmed")

// This is the public CLI and read-only pipe contract, not a serialized PeerStatus.
// Complete describes the observations, not whether any device is ready.
type statusSnapshot struct {
	Busy           bool           `json:"busy"`
	ActiveSessions int            `json:"activeSessions"`
	Version        int            `json:"version"`
	Complete       bool           `json:"complete"`
	Devices        []statusDevice `json:"devices"`
}

type statusDevice struct {
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	Phase    string `json:"phase"`
}

// Use a plain pairing label, not a live hostname, endpoint or status message.
// Fall back to a stable display name for empty, address-like or unsafe labels.
func statusDeviceName(p PeerStatus) string {
	name := strings.TrimSpace(p.Label)
	if name != "" && utf8.RuneCountInString(name) <= 64 && strings.IndexFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != ' ' && r != '-' && r != '_'
	}) < 0 {
		return name
	}
	return rendezvous.ShortID(p.ID)
}

// Take only rows from PeerStatusTracker.Snapshot: it drops expired payloads,
// and accept already checked signatures, ordering and host compatibility.
func makeStatusSnapshot(rows []PeerStatus, complete bool) statusSnapshot {
	n := int(localSessions.Load())
	s := statusSnapshot{Version: statusJSONVersion, Complete: complete, Devices: make([]statusDevice, 0, len(rows)), Busy: n > 0, ActiveSessions: n}
	for _, p := range rows {
		s.Devices = append(s.Devices, statusDevice{p.ID, statusDeviceName(p), peerPhase(p)})
	}
	return s
}

// Input must come from PeerStatusTracker.Snapshot, which expires stale reports.
func peerPhase(p PeerStatus) string {
	switch {
	case !p.PresenceKnown:
		return "unknown"
	case !p.Online:
		return "offline"
	case p.UpdatedAt != 0 && p.Ready && !p.Busy && (p.SessionState == hostOrdinaryDesktop || p.SessionState == hostLoginScreen):
		return "ready"
	default:
		return "waiting"
	}
}

func (s statusSnapshot) writeResult(out io.Writer) error {
	if err := json.NewEncoder(out).Encode(s); err != nil {
		return err
	}
	if !s.Complete {
		return errStatusIncomplete
	}
	return nil
}
