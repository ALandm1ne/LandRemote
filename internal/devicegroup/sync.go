package devicegroup

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"time"

	"landremote/internal/rendezvous"
)

type SyncState string

const (
	Synced   SyncState = "synced"
	Pending  SyncState = "pending"
	Offline  SyncState = "offline"
	Conflict SyncState = "conflict"
)

type PeerSyncStatus struct {
	DeviceID        string    `json:"device_id"`
	AppliedRevision uint64    `json:"applied_revision"`
	ConfirmedAt     int64     `json:"confirmed_at"`
	State           SyncState `json:"state"`
}

func (snap Snapshot) validReceipts() bool {
	if snap.Peers == nil {
		return false
	}
	count := 0
	for _, m := range snap.Group.Roster.Members {
		if m.DeviceID == snap.LocalID {
			continue
		}
		count++
		p := snap.Peers[m.DeviceID]
		if p.DeviceID != m.DeviceID || p.AppliedRevision > snap.Group.RosterRevision ||
			p.ConfirmedAt < 0 || (p.ConfirmedAt == 0) != (p.AppliedRevision == 0) {
			return false
		}
		switch p.State {
		case Synced:
			if p.AppliedRevision != snap.Group.RosterRevision {
				return false
			}
		case Pending, Offline, Conflict:
		default:
			return false
		}
	}
	return len(snap.Peers) == count
}

func (snap *Snapshot) resetPeers(old GroupState) {
	peers := make(map[string]PeerSyncStatus)
	for _, m := range snap.Group.Roster.Members {
		if m.DeviceID == snap.LocalID {
			continue
		}
		p := snap.Peers[m.DeviceID]
		if before, ok := old.Member(m.DeviceID); !ok || before.MembershipID != m.MembershipID {
			p = PeerSyncStatus{}
		}
		p.DeviceID = m.DeviceID
		if p.State != Offline {
			p.State = Pending
		}
		peers[m.DeviceID] = p
	}
	snap.Peers = peers
}

// SyncPayload is the public payload for SignEnvelope with KindGroupSync.
// It contains no receipts, local vetoes or private keys. The entire signed
// WireRelay frame must fit the relay's message limit (64 KiB by default).
func (s GroupState) SyncPayload(kind string) (rendezvous.GroupSyncPayload, error) {
	if err := s.Verify(s.GroupID); err != nil {
		return rendezvous.GroupSyncPayload{}, err
	}
	p := rendezvous.GroupSyncPayload{GroupID: s.GroupID, Revision: s.RosterRevision, AdminRevision: s.AdminRevision, Kind: kind, Digest: s.Digest()}
	switch kind {
	case rendezvous.GroupSyncState:
		data, err := json.Marshal(s)
		if err != nil {
			return rendezvous.GroupSyncPayload{}, err
		}
		p.StateJSON = data
	case rendezvous.GroupSyncAck, rendezvous.GroupSyncRequest:
	default:
		return rendezvous.GroupSyncPayload{}, ErrInvalidState
	}
	return p, nil
}

// ApplyRemote checks both the relay metadata and the independent group
// signatures. Check envelope identity, recipient and replay first.
func (s *Store) ApplyRemote(p rendezvous.GroupSyncPayload) error {
	if p.Kind != rendezvous.GroupSyncState || len(p.StateJSON) > maxStateBytes {
		return ErrInvalidState
	}
	var next GroupState
	if err := jsonv2.Unmarshal(p.StateJSON, &next, jsonv2.RejectUnknownMembers(true)); err != nil ||
		p.GroupID != next.GroupID || p.Revision != next.RosterRevision || p.AdminRevision != next.AdminRevision ||
		p.Digest != next.Digest() {
		return ErrInvalidState
	}
	return s.Apply(next)
}

// Confirm records an ack from a verified envelope sender. A digest mismatch
// marks only this peer. Freezing local authority requires a signed fork.
func (s *Store) Confirm(from string, ack rendezvous.GroupSyncPayload, now time.Time) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return err
	}
	p, ok := snap.Peers[from]
	if !ok || ack.Kind != rendezvous.GroupSyncAck || ack.GroupID != snap.Group.GroupID ||
		len(ack.StateJSON) != 0 || !validID(ack.Digest) {
		return ErrInvalidState
	}
	if ack.Revision != snap.Group.RosterRevision {
		return ErrStaleRevision
	}
	if ack.AdminRevision != snap.Group.AdminRevision || ack.Digest != snap.Group.Digest() {
		p.State = Conflict
		snap.Peers[from] = p
		return errors.Join(ErrEquivocationConflict, s.write(stateFile, snap))
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.Unix() <= 0 {
		return ErrInvalidState
	}
	p.State = Synced
	p.AppliedRevision = ack.Revision
	p.ConfirmedAt = max(now.Unix(), p.ConfirmedAt)
	snap.Peers[from] = p
	return s.write(stateFile, snap)
}

// SetOffline changes availability without fabricating a sync receipt.
func (s *Store) SetOffline(id string, offline bool) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return err
	}
	p, ok := snap.Peers[id]
	if !ok {
		return ErrInvalidMember
	}
	switch {
	case p.State == Conflict:
		return ErrEquivocationConflict
	case offline:
		p.State = Offline
	case p.AppliedRevision == snap.Group.RosterRevision:
		p.State = Synced
	default:
		p.State = Pending
	}
	snap.Peers[id] = p
	return s.write(stateFile, snap)
}
