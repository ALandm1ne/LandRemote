package rendezvous

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	DefaultStateDir = ".local"
	RoleHost        = "host"
	RoleController  = "controller"
)

var (
	ErrPeerUnknown  = errors.New("paired peer unknown")
	ErrPeerRevoked  = errors.New("paired peer revoked")
	ErrStoreCorrupt = errors.New("paired peer store corrupt or unreadable")
)

// Identity holds a device's persistent Ed25519 keypair and derived DeviceID.
type Identity struct {
	DeviceID string
	Public   ed25519.PublicKey
	Private  ed25519.PrivateKey
}

// DeviceIDFromPublic derives the canonical 64-hex-char device_id = SHA-256(pubkey).
func DeviceIDFromPublic(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// ShortID returns a redacted prefix of a device ID suitable for logs.
func ShortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// NewEphemeralIdentity generates an in-memory Ed25519 identity (useful in tests).
func NewEphemeralIdentity() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Identity{
		DeviceID: DeviceIDFromPublic(pub),
		Public:   pub,
		Private:  priv,
	}, nil
}

type storedIdentity struct {
	Version  int    `json:"version"`
	DeviceID string `json:"device_id"`
	Seed     string `json:"seed"` // base64 of 32-byte Ed25519 seed
}

// LoadExistingIdentity never provisions or replaces a resident's signing key.
func LoadExistingIdentity(stateDir string) (*Identity, error) {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	path := filepath.Join(stateDir, "device-key.json")
	data, err := os.ReadFile(path)
	if err == nil {
		var s storedIdentity
		if json.Unmarshal(data, &s) != nil || s.Version != 1 {
			return nil, errors.New("identity: corrupt device-key.json")
		}
		seed, decErr := base64.StdEncoding.DecodeString(s.Seed)
		if decErr != nil || len(seed) != ed25519.SeedSize {
			return nil, errors.New("identity: invalid Ed25519 seed")
		}
		priv := ed25519.NewKeyFromSeed(seed)
		pub := priv.Public().(ed25519.PublicKey)
		id := DeviceIDFromPublic(pub)
		if s.DeviceID != id {
			return nil, errors.New("identity: device_id does not match public key")
		}
		return &Identity{DeviceID: id, Public: pub, Private: priv}, nil
	}
	return nil, fmt.Errorf("identity: read key: %w", err)
}

// LoadOrCreateIdentity loads <stateDir>/device-key.json or creates one atomically.
func LoadOrCreateIdentity(stateDir string) (*Identity, error) {
	id, err := LoadExistingIdentity(stateDir)
	if !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	path := filepath.Join(stateDir, "device-key.json")
	id, err = NewEphemeralIdentity()
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(storedIdentity{
		Version:  1,
		DeviceID: id.DeviceID,
		Seed:     base64.StdEncoding.EncodeToString(id.Private.Seed()),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, append(raw, '\n'), 0600); err != nil {
		return nil, fmt.Errorf("identity: save key: %w", err)
	}
	return id, nil
}

// ReplaceIdentity atomically generates and persists a fresh Ed25519 identity.
func ReplaceIdentity(stateDir string) (*Identity, error) {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	path := filepath.Join(stateDir, "device-key.json")
	id, err := NewEphemeralIdentity()
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(storedIdentity{
		Version:  1,
		DeviceID: id.DeviceID,
		Seed:     base64.StdEncoding.EncodeToString(id.Private.Seed()),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, append(raw, '\n'), 0600); err != nil {
		return nil, fmt.Errorf("identity: replace key: %w", err)
	}
	return id, nil
}

// PeerRecord is a locally pinned paired device record.
type PeerRecord struct {
	DeviceID     string `json:"device_id"`
	PubKey       string `json:"pubkey"` // base64 of 32-byte Ed25519 public key
	Role         string `json:"role"`   // "host" or "controller"
	Label        string `json:"label,omitempty"`
	PairedAt     int64  `json:"paired_at"`
	Revoked      *bool  `json:"revoked"` // explicit boolean, fail-closed on missing
	RevokedEpoch uint64 `json:"revoked_epoch,omitempty"`
	LastLANIP    string `json:"last_lan_ip,omitempty"` // hint only, never trusted for auth
}

func (r PeerRecord) PublicKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(r.PubKey)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, ErrStoreCorrupt
	}
	if DeviceIDFromPublic(ed25519.PublicKey(b)) != r.DeviceID {
		return nil, ErrStoreCorrupt
	}
	return ed25519.PublicKey(b), nil
}

func (r PeerRecord) IsRevoked() bool {
	return r.Revoked == nil || *r.Revoked
}

type peerStoreFile struct {
	Version int                   `json:"version"`
	Peers   map[string]PeerRecord `json:"peers"`
}

// PeerStore manages pinned paired peers in <stateDir>/paired-peers.json with
// fail-closed parsing and atomic updates.
type PeerStore struct {
	path string
	mu   sync.Mutex
}

func NewPeerStore(stateDir string) *PeerStore {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	return &PeerStore{path: filepath.Join(stateDir, "paired-peers.json")}
}

func (s *PeerStore) readLocked() (map[string]PeerRecord, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]PeerRecord), nil
	}
	if err != nil {
		return nil, ErrStoreCorrupt
	}
	var f peerStoreFile
	if json.Unmarshal(data, &f) != nil || f.Version != 1 || f.Peers == nil {
		return nil, ErrStoreCorrupt
	}
	for k, r := range f.Peers {
		if k == "" || r.DeviceID != k || r.Revoked == nil || (r.Role != RoleHost && r.Role != RoleController) {
			return nil, ErrStoreCorrupt
		}
		if _, err := r.PublicKey(); err != nil {
			return nil, ErrStoreCorrupt
		}
	}
	return f.Peers, nil
}

func (s *PeerStore) writeLocked(peers map[string]PeerRecord) error {
	raw, err := json.MarshalIndent(peerStoreFile{Version: 1, Peers: peers}, "", "  ")
	if err != nil {
		return ErrStoreCorrupt
	}
	if err := writeFileAtomic(s.path, append(raw, '\n'), 0600); err != nil {
		return ErrStoreCorrupt
	}
	return nil
}

// List returns all pinned peers sorted by DeviceID.
func (s *PeerStore) List() ([]PeerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return nil, err
	}
	out := make([]PeerRecord, 0, len(peers))
	for _, r := range peers {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out, nil
}

// Get returns a pinned peer by exact DeviceID or unique prefix (>= 8 hex chars).
func (s *PeerStore) Get(idOrPrefix string) (PeerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return PeerRecord{}, err
	}
	return resolvePeerLocked(peers, idOrPrefix)
}

func resolvePeerLocked(peers map[string]PeerRecord, idOrPrefix string) (PeerRecord, error) {
	q := strings.ToLower(strings.TrimSpace(idOrPrefix))
	if q == "" {
		return PeerRecord{}, ErrPeerUnknown
	}
	if r, ok := peers[q]; ok {
		return r, nil
	}
	if len(q) < 8 {
		return PeerRecord{}, ErrPeerUnknown
	}
	var matched *PeerRecord
	for id, r := range peers {
		if strings.HasPrefix(id, q) {
			if matched != nil {
				return PeerRecord{}, fmt.Errorf("ambiguous peer id prefix %q", q)
			}
			rc := r
			matched = &rc
		}
	}
	if matched == nil {
		return PeerRecord{}, ErrPeerUnknown
	}
	return *matched, nil
}

// CheckAllowed returns the pinned peer record only if it exists and is not revoked.
func (s *PeerStore) CheckAllowed(deviceID string) (PeerRecord, ed25519.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return PeerRecord{}, nil, err
	}
	r, ok := peers[deviceID]
	if !ok {
		return PeerRecord{}, nil, ErrPeerUnknown
	}
	if r.IsRevoked() {
		return r, nil, ErrPeerRevoked
	}
	pub, err := r.PublicKey()
	if err != nil {
		return PeerRecord{}, nil, err
	}
	return r, pub, nil
}

// Upsert pins a paired device (clearing revoked only on explicit new pairing).
func (s *PeerStore) Upsert(rec PeerRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec.Role != RoleHost && rec.Role != RoleController {
		return errors.New("peer store: invalid role")
	}
	if _, err := rec.PublicKey(); err != nil {
		return errors.New("peer store: invalid pubkey/device_id")
	}
	if rec.Revoked == nil {
		f := false
		rec.Revoked = &f
	}
	peers, err := s.readLocked()
	if err != nil {
		return err
	}
	peers[rec.DeviceID] = rec
	return s.writeLocked(peers)
}

// SetRevoked sets the local revocation flag for a peer (by full ID or unique prefix).
func (s *PeerStore) SetRevoked(idOrPrefix string, revoked bool, epoch uint64) (PeerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return PeerRecord{}, err
	}
	rec, err := resolvePeerLocked(peers, idOrPrefix)
	if err != nil {
		return PeerRecord{}, err
	}
	v := revoked
	rec.Revoked = &v
	if revoked && epoch > rec.RevokedEpoch {
		rec.RevokedEpoch = epoch
	}
	peers[rec.DeviceID] = rec
	if err := s.writeLocked(peers); err != nil {
		return PeerRecord{}, err
	}
	return rec, nil
}

// UpdateLastLANIP stores the peer's last verified LAN IP as a non-authoritative hint.
func (s *PeerStore) UpdateLastLANIP(deviceID, ip string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return err
	}
	rec, ok := peers[deviceID]
	if !ok {
		return ErrPeerUnknown
	}
	rec.LastLANIP = ip
	peers[deviceID] = rec
	return s.writeLocked(peers)
}

// Remove deletes a peer record locally.
func (s *PeerStore) Remove(idOrPrefix string) (PeerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers, err := s.readLocked()
	if err != nil {
		return PeerRecord{}, err
	}
	rec, err := resolvePeerLocked(peers, idOrPrefix)
	if err != nil {
		return PeerRecord{}, err
	}
	delete(peers, rec.DeviceID)
	if err := s.writeLocked(peers); err != nil {
		return PeerRecord{}, err
	}
	return rec, nil
}

// SignalConfig stores local non-committed rendezvous endpoint settings in <stateDir>/signal-config.json.
type SignalConfig struct {
	URL       string `json:"url"`
	CertPin   string `json:"cert_pin,omitempty"`
	TokenFile string `json:"token_file,omitempty"`
}

func LoadSignalConfig(stateDir string) (SignalConfig, error) {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "signal-config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return SignalConfig{}, nil
	}
	if err != nil {
		return SignalConfig{}, err
	}
	var cfg SignalConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return SignalConfig{}, errors.New("signal-config: invalid JSON")
	}
	return cfg, nil
}

func SaveSignalConfig(stateDir string, cfg SignalConfig) error {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(stateDir, "signal-config.json"), append(raw, '\n'), 0600)
}
