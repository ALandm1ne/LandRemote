package managedstate

import (
	"bytes"
	"math"

	"landremote/internal/rendezvous"
)

// Store is implemented by winsecurestore.Store. The protected writer owns
// the migration fence throughout. Only PublishCurrent may change authority.
type Store interface {
	StageObject(string, []byte) error
	ReadObject(string) ([]byte, error)
	StageManifest(string, []byte) error
	ReadManifest(string) ([]byte, error)
	PublishCurrent(previous, next []byte) error
	ReadCurrent() ([]byte, error)
	RecordTransaction(string, []byte) error
	ReadTransaction(string) ([]byte, error)
}

// Snapshot is private to the protected writer. Identity contains key material.
// Never serialize the snapshot for a management client or log it.
type Snapshot struct {
	DeviceID string
	Identity []byte
	Peers    PeerDocument
	History  HistoryDocument
	Policy   PolicyDocument
	Receipt  Receipt
	Signal   []byte
}

func (s Snapshot) validate() error {
	id, err := rendezvous.DecodeStoredIdentity(s.Identity)
	if err != nil || id.DeviceID != s.DeviceID || !s.Policy.valid() ||
		s.Peers.Schema != Schema || s.Peers.Revision == 0 || s.Peers.Peers == nil ||
		s.History.Schema != Schema || s.History.DenyRevision == 0 || s.History.History == nil ||
		s.Receipt.Schema != Schema || !validHex(s.Receipt.SourceDigest, 64) {
		return ErrInvalid
	}
	for k, p := range s.Peers.Peers {
		h, ok := s.History.History[k]
		if !ok || h.Deleted || p.DeviceID != k || p.PairedAt <= 0 || p.RevokedEpoch != h.RevokedEpoch ||
			(p.Role != rendezvous.RoleHost && p.Role != rendezvous.RoleController) ||
			(p.RevokedEpoch == math.MaxUint64 && !p.Revoked) {
			return ErrInvalid
		}
		if _, err := (rendezvous.PeerRecord{DeviceID: k, PubKey: p.PubKey}).PublicKey(); err != nil {
			return ErrInvalid
		}
	}
	for k, h := range s.History.History {
		_, present := s.Peers.Peers[k]
		if k == s.DeviceID || !validHex(k, 64) || h.DeviceID != k || h.PairRevision == 0 ||
			h.PairRevision > s.Peers.Revision || h.Deleted == present {
			return ErrInvalid
		}
	}
	if s.Signal != nil {
		if _, missing, err := rendezvous.DecodeBundle(s.Signal); err != nil || len(missing) != 0 {
			return ErrCredential
		}
	}
	return nil
}

// stage writes immutable, content-addressed objects. Read every object back
// through the regular generation reader before a commit intent may be recorded.
func stage(store Store, r MigrationRecord, s Snapshot) (CurrentGeneration, error) {
	raw, err := generationBytes(r, s, store.StageObject)
	if err != nil {
		return CurrentGeneration{}, err
	}
	c := CurrentGeneration{Schema, r.InstallationID, r.Candidate, digest(raw), r.TransactionID}
	if err := store.StageManifest(c.ManifestSHA256, raw); err != nil {
		return CurrentGeneration{}, err
	}
	_, err = readGeneration(store, c)
	return c, err
}

// Rebuild the same manifest from preflight during recovery. A nil sink
// computes hashes only, so a missing staged object cannot be recreated.
func generationBytes(r MigrationRecord, s Snapshot, put func(string, []byte) error) ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if put == nil {
		put = func(string, []byte) error { return nil }
	}
	ref := func(kind string, b []byte) ObjectRef { hash := digest(b); return ObjectRef{kind, hash, hash} }
	m := GenerationManifest{
		Schema: Schema, InstallationID: r.InstallationID, TransactionID: r.TransactionID, Generation: r.Candidate,
		Parent: r.Candidate - 1, MinimumReader: MinimumReader, MinimumVersion: MinimumVersion, AcceptedVersion: r.TargetVersion,
		Identity: ref(deviceKey, s.Identity), Files: make(map[string]FileDigest),
		PolicyRevision: s.Policy.Revision, PeerRevision: s.Peers.Revision, DenyRevision: s.History.DenyRevision,
		SharingRevision: 1, SignalRevision: 1, OperatorRevision: 1,
	}
	if err := put(m.Identity.ID, s.Identity); err != nil {
		return nil, err
	}
	if s.Signal != nil {
		signal := ref(signalProfiles, s.Signal)
		m.Signal = &signal
		if err := put(signal.ID, s.Signal); err != nil {
			return nil, err
		}
	}
	for name, obj := range map[string]any{pairingPolicy: s.Policy, pairedPeers: s.Peers, historyFile: s.History, reportFile: s.Receipt} {
		b, err := encode(obj)
		if err != nil {
			return nil, err
		}
		file := FileDigest{uint64(len(b)), digest(b)}
		if err := put(file.SHA256, b); err != nil {
			return nil, err
		}
		m.Files[name] = file
	}
	return encode(m)
}

func readGeneration(store Store, c CurrentGeneration) (Snapshot, error) {
	raw, err := store.ReadManifest(c.ManifestSHA256)
	if err != nil || digest(raw) != c.ManifestSHA256 {
		return Snapshot{}, ErrRecovery
	}
	m, err := decode[GenerationManifest](raw)
	if err != nil {
		return Snapshot{}, ErrRecovery
	}
	if err = m.check(c); err != nil {
		return Snapshot{}, err
	}
	if len(m.Files) != 4 {
		return Snapshot{}, ErrInvalid
	}
	read := func(hash string, limit int) ([]byte, error) {
		if !validHex(hash, 64) {
			return nil, ErrInvalid
		}
		data, err := store.ReadObject(hash)
		if err != nil || len(data) > limit || digest(data) != hash {
			return nil, ErrRecovery
		}
		return data, nil
	}
	var s Snapshot
	s.Identity, err = read(m.Identity.ID, AssetLimit(deviceKey))
	if err != nil {
		return Snapshot{}, err
	}
	id, err := rendezvous.DecodeStoredIdentity(s.Identity)
	if err != nil {
		return Snapshot{}, ErrRecovery
	}
	s.DeviceID = id.DeviceID
	if m.Signal != nil {
		if m.Signal.Kind != signalProfiles || m.Signal.ID != m.Signal.SHA256 {
			return Snapshot{}, ErrInvalid
		}
		s.Signal, err = read(m.Signal.ID, AssetLimit(signalProfiles))
		if err != nil {
			return Snapshot{}, err
		}
	}
	for name, d := range m.Files {
		data, err := read(d.SHA256, MaxBatch)
		if err != nil || uint64(len(data)) != d.Size {
			return Snapshot{}, ErrRecovery
		}
		switch name {
		case pairingPolicy:
			s.Policy, err = DecodePolicy(data)
		case pairedPeers:
			s.Peers, err = decode[PeerDocument](data)
		case historyFile:
			s.History, err = decode[HistoryDocument](data)
		case reportFile:
			s.Receipt, err = decode[Receipt](data)
		default:
			return Snapshot{}, ErrInvalid
		}
		if err != nil {
			return Snapshot{}, err
		}
	}
	if s.Policy.Revision != m.PolicyRevision || s.History.DenyRevision != m.DenyRevision || s.Peers.Revision != m.PeerRevision ||
		s.Receipt.TransactionID != m.TransactionID || m.SharingRevision != 1 || m.SignalRevision != 1 || m.OperatorRevision != 1 {
		return Snapshot{}, ErrInvalid
	}
	return s, s.validate()
}

// ReadCommitted only follows the installation's CURRENT. Admission still
// depends on recovery, SCM and live execution checks.
func ReadCommitted(store Store, install string) (CurrentGeneration, Snapshot, error) {
	raw, err := store.ReadCurrent()
	if err != nil {
		return CurrentGeneration{}, Snapshot{}, err
	}
	c, err := DecodeCurrent(raw, install)
	if err != nil {
		return CurrentGeneration{}, Snapshot{}, err
	}
	s, err := readGeneration(store, c)
	if err != nil {
		return CurrentGeneration{}, Snapshot{}, err
	}
	check, err := store.ReadCurrent()
	if err != nil || !bytes.Equal(check, raw) {
		return CurrentGeneration{}, Snapshot{}, ErrConflict
	}
	return c, s, nil
}
