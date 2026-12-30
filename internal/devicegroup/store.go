package devicegroup

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"landremote/internal/rendezvous"
)

const (
	stateFile     = "group-state.json"
	keyFile       = "group-admin-key.json"
	denyFile      = "group-local-deny.json"
	maxStateBytes = 16 << 20
)

// All handles in this process share the read-modify-write lock. Each
// operation reopens the file, so two handles cannot use stale cached floors.
// The resident process owns writes to its trusted state directory.
var storeMu sync.Mutex

type Store struct {
	dir     string
	localID string
}

func NewStore(dir string, local *rendezvous.Identity) (*Store, error) {
	if local == nil || !validPublic(local.Public, local.DeviceID) {
		return nil, ErrUnauthorized
	}
	if dir == "" {
		dir = rendezvous.DefaultStateDir
	}
	return &Store{dir: dir, localID: local.DeviceID}, nil
}

// Snapshot is local only. Only Group may be exported as remote authority.
type Snapshot struct {
	LocalID  string                    `json:"local_id"`
	Group    GroupState                `json:"group"`
	Conflict bool                      `json:"conflict"`
	Peers    map[string]PeerSyncStatus `json:"peers"`
}

func (s *Store) read(name string, dst any) error {
	limit := int64(maxStateBytes)
	if name == keyFile {
		limit = 4096
	}
	data, err := readPrivate(filepath.Join(s.dir, name), limit)
	if err != nil {
		return err
	}
	defer clear(data)
	if err := jsonv2.Unmarshal(data, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		return ErrInvalidState
	}
	return nil
}

func (s *Store) write(name string, src any) error {
	data, err := json.Marshal(src)
	if err != nil {
		return err
	}
	defer clear(data)
	if len(data) > maxStateBytes {
		return ErrInvalidState
	}
	return writePrivate(filepath.Join(s.dir, name), data)
}

// Initialize is an explicit trust ceremony. Pin expectedGroupID separately
// from the received state. Never replace an existing group or local vetoes.
func (s *Store) Initialize(expectedGroupID string, initial GroupState) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	if err := initial.Verify(expectedGroupID); err != nil {
		return err
	}
	if _, ok := initial.Member(s.localID); !ok {
		return ErrUnauthorized
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(s.dir, stateFile)); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := s.denylist(); errors.Is(err, os.ErrNotExist) {
		if err := s.write(denyFile, LocalDenylist{Version: 1, DeviceIDs: []string{}}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	snap := Snapshot{LocalID: s.localID, Group: initial}
	snap.resetPeers(GroupState{})
	return s.write(stateFile, snap)
}

func (s *Store) load() (Snapshot, error) {
	var snap Snapshot
	if err := s.read(stateFile, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := snap.Group.Verify(snap.Group.GroupID); err != nil {
		return Snapshot{}, err
	}
	if snap.LocalID != s.localID || !snap.validReceipts() {
		return Snapshot{}, ErrInvalidState
	}
	return snap, nil
}

func (s *Store) Load() (Snapshot, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return Snapshot{}, err
	}
	// Retry cleanup after an interruption between publishing revocation
	// and removing the local seed. Authorization always uses the new state.
	if _, active := snap.Group.Admin(s.localID); !active {
		if err := s.removeAdminKey(snap.Group.GroupID); err != nil {
			return Snapshot{}, err
		}
	}
	return snap, nil
}

func (s *Store) removeAdminKey(groupID string) error {
	var stored storedAdmin
	err := s.read(keyFile, &stored)
	defer clear(stored.Seed)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored.DeviceID != s.localID || stored.GroupID != groupID {
		return ErrUnauthorized
	}
	return os.Remove(filepath.Join(s.dir, keyFile))
}

// Apply accepts either a local signed mutation or a verified remote snapshot.
// An exact replay is stale. A verified fork freezes automatic updates.
func (s *Store) Apply(next GroupState) error {
	return s.apply(next, false)
}

// ResolveConflict explicitly selects a newer root-signed checkpoint.
// A routine member edit cannot silently unpause a conflicting store.
func (s *Store) ResolveConflict(next GroupState) error {
	return s.apply(next, true)
}

func (s *Store) apply(next GroupState, resolve bool) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return err
	}
	old := snap.Group
	if err := next.Verify(old.GroupID); err != nil {
		return err
	}
	if next.AdminRevision < old.AdminRevision || next.RosterRevision < old.RosterRevision {
		return ErrStaleRevision
	}
	if resolve {
		if !snap.Conflict || len(next.Edits) > 0 || next.AdminRevision <= old.AdminRevision {
			return ErrUnauthorized
		}
	} else if snap.Conflict {
		return ErrEquivocationConflict
	}

	// A matching admin revision must share the pinned checkpoint and the
	// entire accepted edit prefix, even when several updates were missed.
	fork := next.RosterRevision == old.RosterRevision && next.Digest() != old.Digest()
	if next.AdminRevision == old.AdminRevision && next.RosterRevision > old.RosterRevision {
		n := len(old.Edits)
		fork = !bytes.Equal(next.Checkpoint, old.Checkpoint) || len(next.Edits) <= n ||
			!bytes.Equal(next.link(n), old.link(n))
	}
	if fork {
		snap.Conflict = true
		return errors.Join(ErrEquivocationConflict, s.write(stateFile, snap))
	}
	if next.RosterRevision == old.RosterRevision {
		return ErrStaleRevision
	}
	if next.AdminRevision > old.AdminRevision {
		// An old root checkpoint with new edits cannot supersede a newer
		// locally accepted roster by virtue of those edits alone.
		checkpointRevision := next.RosterRevision - uint64(len(next.Edits))
		if checkpointRevision <= old.RosterRevision {
			return ErrStaleRevision
		}
	}

	snap.Group = next
	snap.Conflict = false
	snap.resetPeers(old)
	if err := s.write(stateFile, snap); err != nil {
		return err
	}
	before, wasAdmin := old.Admin(s.localID)
	after, isAdmin := next.Admin(s.localID)
	if wasAdmin && (!isAdmin || !before.AdminPub.Equal(after.AdminPub)) {
		return s.removeAdminKey(next.GroupID)
	}
	return nil
}

type storedAdmin struct {
	GroupID  string `json:"group_id"`
	DeviceID string `json:"device_id"`
	Seed     []byte `json:"seed"`
}

func (s *Store) SaveAdminKey(k *AdminKey) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return err
	}
	if !snap.Group.authorized(k) || k.DeviceID != s.localID {
		return ErrUnauthorized
	}
	return s.write(keyFile, storedAdmin{k.GroupID, k.DeviceID, k.private[:ed25519.SeedSize]})
}

func (s *Store) LoadAdminKey() (*AdminKey, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	snap, err := s.load()
	if err != nil {
		return nil, err
	}
	var stored storedAdmin
	err = s.read(keyFile, &stored)
	defer clear(stored.Seed)
	if err != nil {
		return nil, err
	}
	if len(stored.Seed) != ed25519.SeedSize || stored.DeviceID != s.localID {
		return nil, ErrUnauthorized
	}
	key := &AdminKey{stored.GroupID, stored.DeviceID, ed25519.NewKeyFromSeed(stored.Seed)}
	if !snap.Group.authorized(key) {
		key.Destroy()
		return nil, ErrUnauthorized
	}
	return key, nil
}

// LocalDenylist is host policy, never a field in a replicated GroupState.
type LocalDenylist struct {
	Version   uint32   `json:"version"`
	DeviceIDs []string `json:"device_ids"`
}

func (d LocalDenylist) Denied(deviceID string) bool {
	_, found := slices.BinarySearch(d.DeviceIDs, deviceID)
	return found
}

func (s *Store) denylist() (LocalDenylist, error) {
	var d LocalDenylist
	if err := s.read(denyFile, &d); err != nil {
		return LocalDenylist{}, err
	}
	if d.Version != 1 || d.DeviceIDs == nil {
		return LocalDenylist{}, ErrInvalidState
	}
	for i, id := range d.DeviceIDs {
		if !validID(id) || i > 0 && d.DeviceIDs[i-1] >= id {
			return LocalDenylist{}, ErrInvalidState
		}
	}
	return d, nil
}

func (s *Store) Denylist() (LocalDenylist, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	return s.denylist()
}

func (s *Store) SetDenied(deviceID string, denied bool) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	if !validID(deviceID) {
		return ErrInvalidMember
	}
	d, err := s.denylist()
	if err != nil {
		return err
	}
	i, found := slices.BinarySearch(d.DeviceIDs, deviceID)
	if found == denied {
		return nil
	}
	if denied {
		d.DeviceIDs = slices.Insert(d.DeviceIDs, i, deviceID)
	} else {
		d.DeviceIDs = slices.Delete(d.DeviceIDs, i, i+1)
	}
	return s.write(denyFile, d)
}
