package main

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"landremote/internal/devicegroup"
	"landremote/internal/peerstate"
	"landremote/internal/rendezvous"
)

// Bump under the writer lease, before publication. This also invalidates other
// handles in this process on same-size writes within one filesystem clock tick.
var accessWrites atomic.Uint64

type pairSubscriber struct {
	path   string
	notify func(string)
}

var pairSubscribers sync.Map

func subscribePairChanges(path string, notify func(string)) func() {
	sub := &pairSubscriber{path, notify}
	pairSubscribers.Store(sub, true)
	return func() { pairSubscribers.Delete(sub) }
}

// Always called after releasing the store writer lease. A re-pair under
// the same device key invalidates the previous generation as well.
func (s *localPeerStore) pairChanged(peer string) {
	s.allowed.Store(nil)
	pairSubscribers.Range(func(key, _ any) bool {
		sub := key.(*pairSubscriber)
		if sub.path == s.path {
			sub.notify(peer)
		}
		return true
	})
}

type accessFileVersion struct {
	info   os.FileInfo
	writes uint64
}

func accessVersion(path string) (accessFileVersion, error) {
	info, err := os.Stat(path)
	return accessFileVersion{info, accessWrites.Load()}, err
}

func (v accessFileVersion) unchanged(path string) bool {
	if v.info == nil || !v.info.Mode().IsRegular() {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() == v.info.Size() && info.ModTime().Equal(v.info.ModTime())
}

func (v accessFileVersion) current(path string) bool {
	return v.unchanged(path) && v.writes == accessWrites.Load()
}

// Separate CLI and resident processes share the JSON peer store. A Go file
// reader on Windows denies delete sharing. Take the writer lease on actual
// reads, but allow the last verified peer to be checked with just a stat.
type localPeerStore struct {
	managed     *b2PeerView
	raw         *rendezvous.PeerStore
	path        string
	pathErr     error
	allowed     atomic.Pointer[allowedPeer]
	group       atomic.Pointer[devicegroup.Store]
	groupAccess [2]atomic.Pointer[groupAccessCache]
}

type allowedPeer struct {
	version accessFileVersion
	record  rendezvous.PeerRecord
	key     ed25519.PublicKey
}

func (p *allowedPeer) copy() (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	// Never expose mutable fields of the shared snapshot.
	r := p.record
	r.Revoked = new(bool) // only allowed records are cached
	return r, append(ed25519.PublicKey(nil), p.key...), nil
}

func openPeerStore(dir string) *localPeerStore {
	if dir == "" {
		dir = rendezvous.DefaultStateDir
	}
	// Resolve once so a hot input check reads and locks the same pinned file.
	path, err := canonicalStorePath(filepath.Join(dir, "paired-peers.json"))
	if err != nil {
		return &localPeerStore{pathErr: err}
	}
	return &localPeerStore{raw: rendezvous.NewPeerStore(filepath.Dir(path)), path: path}
}

func (s *localPeerStore) lock() (func(), error) {
	if s.managed != nil {
		return nil, errManagedUnavailable // never open a standalone file in a worker
	}
	if s.pathErr != nil {
		return nil, s.pathErr
	}
	return lockStore(s.path)
}

func (s *localPeerStore) Get(id string) (rendezvous.PeerRecord, error) {
	if s.managed != nil {
		rec, _, err := s.managed.allowed(id)
		return rec, err
	}
	release, err := s.lock()
	if err != nil {
		return rendezvous.PeerRecord{}, err
	}
	defer release()
	return s.raw.Get(id)
}

func (s *localPeerStore) List() ([]rendezvous.PeerRecord, error) {
	if s.managed != nil {
		var peers []rendezvous.PeerRecord
		for id := range s.managed.controllers {
			if rec, _, err := s.managed.allowed(id); err == nil {
				peers = append(peers, rec)
			}
		}
		return peers, nil
	}
	release, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer release()
	return s.raw.List()
}

func (s *localPeerStore) CheckAllowed(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	if s.managed != nil {
		return s.managed.allowed(id)
	}
	if p := s.allowed.Load(); p != nil && p.record.DeviceID == id {
		if p.version.current(s.path) {
			return p.copy()
		}
		s.allowed.CompareAndSwap(p, nil)
	}
	release, err := s.lock()
	if err != nil {
		return rendezvous.PeerRecord{}, nil, err
	}
	defer release()
	version, statErr := accessVersion(s.path)
	record, key, err := s.raw.CheckAllowed(id)
	if err != nil {
		return record, nil, err
	}
	if statErr != nil || !version.unchanged(s.path) {
		return rendezvous.PeerRecord{}, nil, rendezvous.ErrStoreCorrupt
	}
	p := &allowedPeer{version, record, key}
	s.allowed.Store(p)
	return p.copy()
}

func samePair(original, current rendezvous.PeerRecord) bool {
	return original.DeviceID == current.DeviceID && original.Role == current.Role &&
		original.PairedAt == current.PairedAt && original.RevokedEpoch == current.RevokedEpoch
}

func (s *localPeerStore) updateHint(verified rendezvous.PeerRecord, ip string) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer release()
	current, _, err := s.raw.CheckAllowed(verified.DeviceID)
	if err != nil {
		return err
	}
	if current.Role == rendezvous.RoleBoth && rendezvous.ValidPeerRole(verified.Role) {
		current.Role = verified.Role
	}
	if !samePair(verified, current) {
		return errors.New("peer pairing changed before address update")
	}
	if current.LastLANIP == ip {
		return nil
	}
	accessWrites.Add(1)
	return s.raw.UpdateLastLANIP(verified.DeviceID, ip)
}

var errPeerEpochExhausted = peerstate.ErrEpochExhausted

// Upsert installs a new pairing, including an explicit re-pair of a known
// key. A new record has a fresh marker even after same-second remove/re-pair.
func (s *localPeerStore) Upsert(r rendezvous.PeerRecord) error {
	return s.writePair(r, peerstate.UpsertLocked)
}

// Only a completed, explicit pairing ceremony can extend a live pin.
func (s *localPeerStore) UpsertMerged(r rendezvous.PeerRecord) error {
	return s.writePair(r, peerstate.UpsertMergedLocked)
}

func (s *localPeerStore) writePair(r rendezvous.PeerRecord, write func(*rendezvous.PeerStore, rendezvous.PeerRecord) error) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer s.pairChanged(r.DeviceID)
	defer release()
	accessWrites.Add(1)
	return write(s.raw, r)
}

// Keep the outbound generation and its route leases intact. Inbound checks
// require the controller direction even if the key and epoch still match.
func (s *localPeerStore) removeInbound(id string) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer release()
	r, _, err := s.raw.CheckAllowed(id)
	if err != nil {
		return err
	}
	if r.Role != rendezvous.RoleBoth {
		return rendezvous.ErrPeerUnknown
	}
	r.Role = rendezvous.RoleHost
	accessWrites.Add(1)
	return s.raw.Upsert(r)
}

func (s *localPeerStore) SetRevoked(id string, revoke bool, epoch uint64) (rendezvous.PeerRecord, error) {
	release, err := s.lock()
	if err != nil {
		return rendezvous.PeerRecord{}, err
	}
	defer s.pairChanged(id)
	defer release()
	accessWrites.Add(1)
	r, err := s.raw.Get(id)
	if err != nil {
		return r, err
	}
	if r.RevokedEpoch == ^uint64(0) {
		r, err = s.raw.SetRevoked(r.DeviceID, true, r.RevokedEpoch)
		if err != nil {
			return r, err
		}
		return r, errPeerEpochExhausted
	}
	if revoke {
		epoch = max(epoch, r.RevokedEpoch+1)
	}
	return s.raw.SetRevoked(r.DeviceID, revoke, epoch)
}

func (s *localPeerStore) Remove(id string) (rendezvous.PeerRecord, error) {
	release, err := s.lock()
	if err != nil {
		return rendezvous.PeerRecord{}, err
	}
	defer s.pairChanged(id)
	defer release()
	accessWrites.Add(1)
	return s.raw.Remove(id)
}
