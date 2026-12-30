package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"maps"
	"reflect"
	"strconv"
	"sync/atomic"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

// This installation-scoped journal can only subtract authority from CURRENT.
// A new generation must explicitly reconcile it under the maintenance fence.
// Never treat absence (even after SCM removal) as a clean installation.
type denyJournal struct {
	Current            managedstate.CurrentGeneration `json:"current"`
	Floor              uint64                         `json:"deny_floor,string"`
	Pending            string                         `json:"pending_operation"`
	PendingScope       revocationScope                `json:"pending_scope"`
	PendingPeer        string                         `json:"pending_peer"`
	Policy             managedstate.PolicyDocument    `json:"policy"`
	BlockSharing       bool                           `json:"block_sharing"`
	BlockedPeers       map[string]bool                `json:"blocked_peers"`
	BlockedControllers map[string]bool                `json:"blocked_controllers,omitempty"`
	Key                [32]byte                       `json:"replay_key"`
	Receipts           []manageipc.Receipt            `json:"receipts"`
}

func (d *denyJournal) controllerBlocked(id string) bool {
	return d.BlockedPeers[id] || d.BlockedControllers[id]
}

type denyStore interface {
	ReadCurrent() ([]byte, error)
	ReadTransaction(string) ([]byte, error)
	RecordTransaction(string, []byte) error
}

type serviceStateWriter struct {
	store  denyStore
	replay *manageipc.Replay
	latest atomic.Pointer[denyJournal]
}

// Independent of the controller-policy journal and its queue. The protected
// store compares expected against the floor again under its machine lock.
func (a *hostAudioAuthority) persist(expected, mode string) (hostAudioPolicyRecord, error) {
	n, ok := audioGeneration(expected)
	if !ok || n == ^uint64(0) || a.store == nil || a.ctx.Err() != nil || mode != "endpoint" && mode != "off" {
		return hostAudioPolicyRecord{}, errHostAudioDenied
	}
	record := hostAudioPolicyRecord{Version: 1, Generation: strconv.FormatUint(n+1, 10), Mode: mode}
	if err := a.store.write(a.sid, expected, record); err != nil {
		// A failed read-back may already have advanced the durable floor.
		// Refresh only the CAS cursor. Never restore an allow from disk.
		current, _, readErr := a.store.read(a.sid)
		if after, valid := audioGeneration(current.Generation); readErr == nil && valid && after >= n {
			return hostAudioPolicyRecord{Generation: current.Generation}, err
		}
		return hostAudioPolicyRecord{}, err
	}
	return record, nil
}

func denialID(install string) string {
	hash := sha256.Sum256([]byte("LandRemote/B2/denials/" + install))
	return hex.EncodeToString(hash[:16])
}

func currentMatches(store denyStore, current managedstate.CurrentGeneration) bool {
	raw, err := store.ReadCurrent()
	if err != nil {
		return false
	}
	c, err := managedstate.DecodeCurrent(raw, current.InstallationID)
	return err == nil && c == current
}

func (d denyJournal) persist(store denyStore) error {
	if !currentMatches(store, d.Current) {
		return managedstate.ErrConflict
	}
	key := denialID(d.Current.InstallationID)
	raw, err := json.Marshal(d, json.Deterministic(true))
	if err != nil {
		return err
	}
	if err = store.RecordTransaction(key, raw); err != nil {
		return err
	}
	back, err := store.ReadTransaction(key)
	if err != nil || !bytes.Equal(raw, back) || !currentMatches(store, d.Current) {
		return managedstate.ErrRecovery
	}
	return nil
}

// Only first installation under verified maintenance can initialize this
// record. Startup, repair and restart must always open an existing journal.
func initializeDenials(store denyStore, c managedstate.CurrentGeneration, s managedstate.Snapshot) error {
	if c.Generation != 1 || s.History.DenyRevision == 0 || c.TransactionID == denialID(c.InstallationID) {
		return managedstate.ErrRecovery
	}
	if _, err := store.ReadTransaction(denialID(c.InstallationID)); !errors.Is(err, fs.ErrNotExist) {
		return managedstate.ErrConflict
	}
	d := denyJournal{Current: c, Floor: s.History.DenyRevision, Policy: s.Policy, BlockedPeers: make(map[string]bool)}
	rand.Read(d.Key[:])
	return d.persist(store)
}

func openServiceWriter(store denyStore, c managedstate.CurrentGeneration, s managedstate.Snapshot) (*serviceStateWriter, error) {
	raw, err := store.ReadTransaction(denialID(c.InstallationID))
	if err != nil {
		return nil, err
	}
	var d denyJournal
	if json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)) != nil {
		return nil, managedstate.ErrRecovery
	}
	canonical, err := json.Marshal(d, json.Deterministic(true))
	if err != nil || !bytes.Equal(raw, canonical) || d.Current != c || d.Pending != "" || d.PendingScope != 0 ||
		d.PendingPeer != "" || d.Floor < s.History.DenyRevision ||
		d.Policy.Revision < s.Policy.Revision || d.BlockedPeers == nil || !currentMatches(store, c) {
		return nil, managedstate.ErrRecovery
	}
	policy, err := json.Marshal(d.Policy)
	if err != nil {
		return nil, err
	}
	if _, err = managedstate.DecodePolicy(policy); err != nil {
		return nil, err
	}
	base, actual := s.Policy.Policies[managedstate.ControllerPolicy], d.Policy.Policies[managedstate.ControllerPolicy]
	if base.Revoked && !actual.Revoked || !base.UnattendedLogin && actual.UnattendedLogin ||
		base != actual && d.Policy.Revision == s.Policy.Revision {
		return nil, managedstate.ErrFloor
	}
	for peer, blocked := range d.BlockedPeers {
		if _, ok := s.Peers.Peers[peer]; !ok || !blocked {
			return nil, managedstate.ErrRecovery
		}
	}
	for peer, blocked := range d.BlockedControllers {
		if !blocked || s.Peers.Peers[peer].Role != rendezvous.RoleBoth {
			return nil, managedstate.ErrRecovery
		}
	}
	// A well-formed receipt page alone does not establish that the selected
	// policy incorporates its denials. The final receipt is never evicted.
	floor := s.History.DenyRevision
	for _, receipt := range d.Receipts {
		if receipt.Target != c.InstallationID || receipt.Generation == 0 || receipt.Generation > c.Generation ||
			receipt.Code != "ok" || receipt.Revision <= floor {
			return nil, managedstate.ErrRecovery
		}
		switch receipt.Operation {
		case "policy.revoke":
			if !actual.Revoked {
				return nil, managedstate.ErrFloor
			}
		case "policy.login.revoke":
			if actual.UnattendedLogin {
				return nil, managedstate.ErrFloor
			}
		case "sharing.restrict":
			if !d.BlockSharing {
				return nil, managedstate.ErrFloor
			}
		case "peers.revoke":
			if len(d.BlockedPeers) == 0 && len(d.BlockedControllers) == 0 {
				return nil, managedstate.ErrFloor
			}
		case "peers.revoke-all":
			// Subsequent generations may add newly approved pairings.
			if receipt.Generation == c.Generation && len(d.BlockedPeers) != len(s.Peers.Peers) {
				return nil, managedstate.ErrFloor
			}
		case "inbound.disconnect":
		default:
			return nil, managedstate.ErrRecovery
		}
		floor = receipt.Revision
	}
	if floor != d.Floor || d.Policy.Revision-s.Policy.Revision > d.Floor-s.History.DenyRevision ||
		len(d.Receipts) == 0 && (d.BlockSharing || len(d.BlockedPeers) != 0 || len(d.BlockedControllers) != 0) {
		return nil, managedstate.ErrFloor
	}
	ledger, err := manageipc.NewReplay(d.Key, d.Receipts)
	if err != nil {
		return nil, err
	}
	writer := &serviceStateWriter{store: store, replay: ledger}
	writer.latest.Store(&d)
	return writer, nil
}

// carryRepairDenials runs only inside the same maintenance fence as the
// approved CURRENT publication. Both snapshots have been independently read
// through the protected store. No startup or recovery path may infer this
// transition from a stale journal after an interrupted publication.
func (w *serviceStateWriter) carryRepairDenials(r managedstate.MigrationRecord, before managedstate.Snapshot, current managedstate.CurrentGeneration, after managedstate.Snapshot) error {
	d := *w.latest.Load()
	if r.Phase != managedstate.Committed || r.SourceFormat != "managed-v2" || r.FailureCode != "" ||
		r.Candidate < 2 || r.Candidate-1 != d.Current.Generation || r.Candidate != current.Generation ||
		r.InstallationID != d.Current.InstallationID || r.InstallationID != current.InstallationID ||
		r.TransactionID == d.Current.TransactionID || r.TransactionID != current.TransactionID ||
		r.ManifestSHA256 != current.ManifestSHA256 || r.DenyRevision != before.History.DenyRevision ||
		r.SourceDigest != before.Receipt.SourceDigest || before.Receipt.TransactionID != d.Current.TransactionID ||
		d.Pending != "" || d.Floor < r.DenyRevision {
		return managedstate.ErrRecovery
	}
	// Repair may update the migration receipt's transaction ID only.
	before.Receipt.TransactionID = current.TransactionID
	if !reflect.DeepEqual(before, after) {
		return managedstate.ErrChanged
	}
	expected, err := json.Marshal(d, json.Deterministic(true))
	if err != nil {
		return err
	}
	raw, err := w.store.ReadTransaction(denialID(r.InstallationID))
	if err != nil || !bytes.Equal(raw, expected) {
		return managedstate.ErrChanged
	}
	// Preserve the exact policy, restrictions, deny floor and replay ledger.
	// Historical receipts retain the generation of the original commit.
	d.Current = current
	if err := d.persist(w.store); err != nil {
		return err
	}
	_, err = openServiceWriter(w.store, current, after)
	return err
}

// Called in deny-floor order by Restrict. A crash after the first publication
// leaves Pending set. The restart path refuses to grant until reconciled.
func (w *serviceStateWriter) restrict(attempt *manageipc.Attempt, cmd manageipc.Command, snap ExecutionSnapshot, state *managedstate.Snapshot) error {
	d := *w.latest.Load()
	if attempt == nil || d.Pending != "" || snap.GrantDenyFloor == 0 || snap.GrantDenyFloor != d.Floor+1 {
		return managedstate.ErrFloor
	}
	d.Pending, d.PendingScope, d.Floor = cmd.Request.OperationID, snap.Scope, snap.GrantDenyFloor
	all := cmd.Request.Operation == "peers.revoke-all"
	if all && (snap.Scope != revokePair || state == nil) {
		return managedstate.ErrInvalid
	}
	if snap.Scope == revokePair && !all {
		peer, ok := cmd.Body.(manageipc.PeerTarget)
		if !ok || peer.DeviceID == "" {
			return managedstate.ErrInvalid
		}
		d.PendingPeer = peer.DeviceID
	}
	if err := d.persist(w.store); err != nil {
		return err
	}
	var err error
	off := false
	switch snap.Scope {
	case revokeControl:
		d.Policy, err = d.Policy.Change(d.Policy.Revision, &off, nil, d.Pending)
	case revokeLogin:
		d.Policy, err = d.Policy.Change(d.Policy.Revision, nil, &off, d.Pending)
	case revokeSharing:
		d.BlockSharing = true
	case revokePair:
		if !all && state != nil && cmd.Body.(manageipc.PeerTarget).Role == rendezvous.RoleController &&
			state.Peers.Peers[d.PendingPeer].Role == rendezvous.RoleBoth {
			d.BlockedControllers = maps.Clone(d.BlockedControllers)
			if d.BlockedControllers == nil {
				d.BlockedControllers = make(map[string]bool)
			}
			d.BlockedControllers[d.PendingPeer] = true
		} else {
			d.BlockedPeers = maps.Clone(d.BlockedPeers)
			if all {
				for id := range state.Peers.Peers {
					d.BlockedPeers[id] = true
				}
			} else {
				d.BlockedPeers[d.PendingPeer] = true
			}
		}
	case revokeSession:
		// Session grants are ephemeral. The durable floor prevents reuse.
	default:
		return managedstate.ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = attempt.Commit(d.Current.Generation, d.Floor, "ok", time.Now(), func(page []manageipc.Receipt) error {
		d.Pending, d.PendingScope, d.PendingPeer, d.Receipts = "", 0, "", page
		return d.persist(w.store)
	})
	if err == nil {
		w.latest.Store(&d)
	}
	return err
}
