package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"landremote/internal/clientcore"
	"landremote/internal/rendezvous"
)

const (
	peerFile      = "paired-peers.json"
	signalFile    = "signal-config.json"
	profileFile   = "signal-profiles.json"
	maxStoreBytes = 1 << 20
)

// Multiple clients in one app can open the same state directory. Serialize
// provisioning and read-modify-rename transactions across those handles.
var (
	provisionMu sync.Mutex
	peersMu     sync.Mutex
	signalMu    sync.Mutex
)

type mobileStore struct {
	stateDir string
	identity *rendezvous.Identity
	secrets  secretStoreBridge
}

var errSASUnconfirmed = errors.New("controller: unconfirmed SAS")

var _ clientcore.PeerRepository = (*mobileStore)(nil)

// The public device ID binds this directory to the key in native storage.
// Once provisioned a missing key must never be interpreted as first use.
type peerSnapshot struct {
	Version    int                              `json:"version"`
	DeviceID   string                           `json:"device_id"`
	Peers      map[string]rendezvous.PeerRecord `json:"peers"`
	PendingSAS map[string]string                `json:"pending_sas,omitempty"`
	Display    displayPreferences               `json:"display,omitempty"`
}

// A damaged optional setting must not lock out an otherwise valid pairing.
// Ignore such settings with consent off, retaining the strict peer schema.
type displayPreferences map[string]savedDisplayPreference

type savedDisplayPreference struct {
	PairedAt     int64             `json:"paired_at"`
	RevokedEpoch uint64            `json:"revoked_epoch"`
	Settings     displayPreference `json:"settings"`
}

func (prefs *displayPreferences) UnmarshalJSON(raw []byte) error {
	type values displayPreferences
	var decoded values
	if json.Unmarshal(raw, &decoded, json.RejectUnknownMembers(true)) == nil {
		*prefs = displayPreferences(decoded)
	}
	return nil
}

func openStore(stateDir string, secrets SecretStore) (*mobileStore, error) {
	if secrets == nil {
		return nil, errSecretUnavailable
	}
	if !secrets.Available() {
		return nil, errStoreLocked
	}
	provisionMu.Lock()
	defer provisionMu.Unlock()
	dir, err := filepath.Abs(stateDir)
	if err != nil || dir == filepath.Dir(dir) || os.MkdirAll(dir, 0700) != nil {
		return nil, rendezvous.ErrStoreCorrupt
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || os.Chmod(dir, 0700) != nil {
		return nil, rendezvous.ErrStoreCorrupt
	}
	// A desktop state directory needs explicit migration. Never read a
	// resident's plaintext key or silently create a second identity.
	if _, err := os.Lstat(filepath.Join(dir, "device-key.json")); !errors.Is(err, os.ErrNotExist) {
		return nil, errStoreLocked
	}
	s := &mobileStore{stateDir: dir, secrets: secretStoreBridge{native: secrets}}
	for _, name := range []string{peerFile, signalFile, profileFile} {
		if err := s.checkFile(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	_, err = os.Lstat(filepath.Join(dir, peerFile))
	fresh := errors.Is(err, os.ErrNotExist)
	if err := s.loadIdentity(fresh); err != nil {
		return nil, err
	}
	peersMu.Lock()
	defer peersMu.Unlock()
	if fresh {
		err = s.writeJSON(peerFile, peerSnapshot{Version: 1, DeviceID: s.identity.DeviceID, Peers: make(map[string]rendezvous.PeerRecord)})
	} else {
		_, err = s.readPeers()
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *mobileStore) checkFile(name string) error {
	path := filepath.Join(s.stateDir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxStoreBytes ||
		info.Mode().Perm() != 0600 && os.Chmod(path, 0600) != nil {
		return rendezvous.ErrStoreCorrupt
	}
	return nil
}

func (s *mobileStore) readJSON(name string, dst any) error {
	if err := s.checkFile(name); err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(s.stateDir, name))
	if err != nil || len(data) > maxStoreBytes || json.Unmarshal(data, dst, json.RejectUnknownMembers(true)) != nil {
		return rendezvous.ErrStoreCorrupt
	}
	return nil
}

func (s *mobileStore) writeJSON(name string, src any) error {
	data, err := json.Marshal(src)
	if err != nil || len(data) > maxStoreBytes {
		return rendezvous.ErrStoreCorrupt
	}
	f, err := os.CreateTemp(s.stateDir, ".lr-mobile-*")
	if err != nil {
		return rendezvous.ErrStoreCorrupt
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || os.Rename(f.Name(), filepath.Join(s.stateDir, name)) != nil {
		return rendezvous.ErrStoreCorrupt
	}
	return nil
}

func (s *mobileStore) validPeer(r rendezvous.PeerRecord) bool {
	pub, err := r.PublicKey()
	if err != nil || r.DeviceID == s.identity.DeviceID || base64.StdEncoding.EncodeToString(pub) != r.PubKey ||
		r.Role != rendezvous.RoleHost || r.PairedAt <= 0 || r.Revoked == nil ||
		!utf8.ValidString(r.Label) || utf8.RuneCountInString(r.Label) > 64 || strings.IndexFunc(r.Label, unicode.IsControl) >= 0 {
		return false
	}
	if r.LastLANIP != "" {
		ip, err := netip.ParseAddr(r.LastLANIP)
		return err == nil && ip.Zone() == "" && !ip.Is4In6() && ip.IsPrivate()
	}
	return true
}

func (s *mobileStore) readPeers() (peerSnapshot, error) {
	var data peerSnapshot
	if s.readJSON(peerFile, &data) != nil || data.Version != 1 || data.Peers == nil {
		return peerSnapshot{}, rendezvous.ErrStoreCorrupt
	}
	if data.DeviceID != s.identity.DeviceID {
		return peerSnapshot{}, errStoreLocked
	}
	for id, r := range data.Peers {
		if id != r.DeviceID || !s.validPeer(r) || r.RevokedEpoch == 0 {
			return peerSnapshot{}, rendezvous.ErrStoreCorrupt
		}
	}
	for id, sas := range data.PendingSAS {
		r, ok := data.Peers[id]
		if !ok || r.IsRevoked() || !validSAS(sas) {
			return peerSnapshot{}, rendezvous.ErrStoreCorrupt
		}
	}
	return data, nil
}

func validSAS(sas string) bool { return len(sas) == 6 && strings.Trim(sas, "0123456789") == "" }

func (s *mobileStore) List() ([]rendezvous.PeerRecord, error) {
	peers, _, err := s.directory()
	return peers, err
}

func (s *mobileStore) directory() ([]rendezvous.PeerRecord, map[string]string, error) {
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return nil, nil, err
	}
	out := make([]rendezvous.PeerRecord, 0, len(data.Peers))
	for _, r := range data.Peers {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out, data.PendingSAS, nil
}

func (s *mobileStore) confirmPair(id string) error {
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return err
	}
	r, ok := data.Peers[id]
	if !ok {
		return rendezvous.ErrPeerUnknown
	}
	if r.IsRevoked() {
		return rendezvous.ErrPeerRevoked
	}
	delete(data.PendingSAS, id)
	return s.writeJSON(peerFile, data)
}

func (s *mobileStore) CheckAllowed(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	r, _, err := s.allowedPeer(id)
	if err != nil {
		return r, nil, err
	}
	pub, err := r.PublicKey()
	return r, pub, err
}

func (s *mobileStore) allowedPeer(id string) (rendezvous.PeerRecord, displayPreference, error) {
	if !s.secrets.Available() {
		return rendezvous.PeerRecord{}, displayPreference{}, errStoreLocked
	}
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return rendezvous.PeerRecord{}, displayPreference{}, err
	}
	r, ok := data.Peers[id]
	if !ok {
		return r, displayPreference{}, rendezvous.ErrPeerUnknown
	}
	if r.IsRevoked() {
		return r, displayPreference{}, rendezvous.ErrPeerRevoked
	}
	if _, pending := data.PendingSAS[id]; pending {
		return r, displayPreference{}, errSASUnconfirmed
	}
	entry := data.Display[id]
	pref := entry.Settings
	if entry.PairedAt != r.PairedAt || entry.RevokedEpoch != r.RevokedEpoch || !pref.Enabled {
		return r, displayPreference{}, nil
	}
	if pref.OnConnect != nil {
		if _, _, ok := pref.OnConnect.target(); !ok {
			return r, displayPreference{}, nil
		}
	}
	return r, pref, nil
}

// Never let a late acknowledgement restore consent across re-pairing.
func (s *mobileStore) saveDisplay(peer rendezvous.PeerRecord, pref displayPreference) error {
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return err
	}
	id := peer.DeviceID
	r, ok := data.Peers[id]
	if !ok || r.IsRevoked() || r.PairedAt != peer.PairedAt || r.RevokedEpoch != peer.RevokedEpoch ||
		r.PubKey != peer.PubKey || data.PendingSAS[id] != "" {
		return rendezvous.ErrPeerRevoked
	}
	if pref.Enabled {
		if data.Display == nil {
			data.Display = make(displayPreferences)
		}
		data.Display[id] = savedDisplayPreference{r.PairedAt, r.RevokedEpoch, pref}
	} else {
		delete(data.Display, id)
	}
	return s.writeJSON(peerFile, data)
}

func (s *mobileStore) Upsert(r rendezvous.PeerRecord) error {
	return s.savePeer(r, "")
}

// Only a newly authenticated pairing can supersede a local revocation.
func (s *mobileStore) pairPeer(r rendezvous.PeerRecord, sas string) error {
	if !validSAS(sas) {
		return errInvalidRequest
	}
	return s.savePeer(r, sas)
}

func (s *mobileStore) savePeer(r rendezvous.PeerRecord, sas string) error {
	paired := sas != ""
	if !s.validPeer(r) || paired && r.IsRevoked() {
		return errInvalidRequest
	}
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return err
	}
	old, exists := data.Peers[r.DeviceID]
	if exists && !paired && (old.IsRevoked() || old.PairedAt != r.PairedAt || r.RevokedEpoch < old.RevokedEpoch) {
		return rendezvous.ErrPeerRevoked
	}
	if old.RevokedEpoch == math.MaxUint64 || !r.IsRevoked() && max(r.RevokedEpoch, old.RevokedEpoch+1) == math.MaxUint64 {
		return rendezvous.ErrPeerRevoked
	}
	if paired {
		if data.PendingSAS == nil {
			data.PendingSAS = make(map[string]string)
		}
		data.PendingSAS[r.DeviceID] = sas
	} else if r.IsRevoked() {
		delete(data.PendingSAS, r.DeviceID)
	}
	// A label-only edit still fences late callbacks, but does not change
	// the confirmed pairing that owns an existing display preference.
	rename := exists && !paired && !r.IsRevoked() && data.PendingSAS[r.DeviceID] == "" &&
		r.Label != old.Label && r.RevokedEpoch == old.RevokedEpoch && r.PubKey == old.PubKey &&
		r.Role == old.Role && r.LastLANIP == old.LastLANIP
	r.RevokedEpoch = max(r.RevokedEpoch, old.RevokedEpoch+1)
	data.Peers[r.DeviceID] = r
	if d, ok := data.Display[r.DeviceID]; ok && rename && d.PairedAt == old.PairedAt && d.RevokedEpoch == old.RevokedEpoch {
		d.RevokedEpoch = r.RevokedEpoch
		data.Display[r.DeviceID] = d
	} else {
		delete(data.Display, r.DeviceID)
	}
	return s.writeJSON(peerFile, data)
}

func (s *mobileStore) SetRevoked(id string, revoked bool, epoch uint64) (rendezvous.PeerRecord, error) {
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return rendezvous.PeerRecord{}, err
	}
	r, ok := data.Peers[id]
	if !ok {
		return r, rendezvous.ErrPeerUnknown
	}
	if !revoked || r.RevokedEpoch == math.MaxUint64 {
		return r, rendezvous.ErrPeerRevoked
	}
	r.Revoked, r.RevokedEpoch = &revoked, max(epoch, r.RevokedEpoch+1)
	data.Peers[id] = r
	delete(data.PendingSAS, id)
	delete(data.Display, id)
	return r, s.writeJSON(peerFile, data)
}

func (s *mobileStore) UpdateHint(verified rendezvous.PeerRecord, ip string) error {
	peersMu.Lock()
	defer peersMu.Unlock()
	data, err := s.readPeers()
	if err != nil {
		return err
	}
	r := data.Peers[verified.DeviceID]
	if r.IsRevoked() || verified.IsRevoked() || r.PubKey != verified.PubKey || r.PairedAt != verified.PairedAt || r.RevokedEpoch != verified.RevokedEpoch {
		return rendezvous.ErrPeerRevoked
	}
	r.LastLANIP = ip
	if !s.validPeer(r) {
		return errInvalidRequest
	}
	data.Peers[r.DeviceID] = r
	return s.writeJSON(peerFile, data)
}

type signalSettings struct {
	URL      string `json:"url"`
	CertPin  string `json:"cert_pin,omitempty"`
	TLSName  string `json:"tls_name,omitempty"`
	TokenRef string `json:"token_ref,omitempty"`
}

func (cfg signalSettings) valid(hasToken bool) bool {
	if len(cfg.URL) > 2048 || len(cfg.CertPin) > 102 || strings.TrimSpace(cfg.CertPin) != cfg.CertPin {
		return false
	}
	scheme, addr, _ := strings.Cut(cfg.URL, "://")
	if cfg.TLSName != "" && (scheme != rendezvous.TransportTCPTLS || !rendezvous.ValidEndpointHost(cfg.TLSName)) {
		return false
	}
	switch scheme {
	case rendezvous.TransportTCP, rendezvous.TransportTCPTLS:
		if hasToken || !rendezvous.ValidDirectPairAddr(addr) {
			return false
		}
		if cfg.CertPin == "" {
			return true
		}
		_, err := rendezvous.NormalizePin(cfg.CertPin)
		return scheme == rendezvous.TransportTCPTLS && err == nil
	case "wss":
		// Reuse the public profile schema's URL, credential and TLS checks.
		p := rendezvous.SignalProfile{ID: "mobile", Name: "Mobile", Mode: rendezvous.ModeSignalServer,
			URL: cfg.URL, TLSPolicy: rendezvous.TLSSystemCA, CertPinSHA256: cfg.CertPin}
		if cfg.CertPin != "" {
			p.TLSPolicy = rendezvous.TLSPinnedCert
		}
		raw, err := json.Marshal(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}})
		if err != nil {
			return false
		}
		_, _, err = rendezvous.DecodeBundle(raw)
		return err == nil
	}
	return false
}

// Bind each credential to its exact destination. Even a redirected config
// carrying the same public reference cannot retrieve a previous token.
func (cfg signalSettings) secretKey() string {
	hash := sha256.Sum256([]byte(cfg.URL + "\x00" + cfg.CertPin + "\x00" + cfg.TokenRef))
	return "landremote.controller.signal." + hex.EncodeToString(hash[:])
}

func (s *mobileStore) readSignal() (signalSettings, error) {
	var cfg signalSettings
	err := s.readJSON(signalFile, &cfg)
	if errors.Is(err, os.ErrNotExist) {
		return signalSettings{}, nil
	}
	if err != nil || cfg.URL != "" && !cfg.valid(cfg.TokenRef != "") {
		return signalSettings{}, rendezvous.ErrStoreCorrupt
	}
	return cfg, nil
}

func (s *mobileStore) signalConfig() (signalSettings, string, error) {
	cfg, source, err := s.activeSignal()
	if err != nil {
		return signalSettings{}, "", err
	}
	if source == "builtin" {
		return cfg, defaultSignalToken, nil
	}
	if cfg.TokenRef == "" {
		return cfg, "", nil
	}
	token, err := s.secrets.Get(context.Background(), cfg.secretKey())
	defer clear(token)
	if err != nil || len(token) == 0 {
		return signalSettings{}, "", errStoreLocked
	}
	return cfg, string(token), nil
}

func validToken(token string) bool {
	return len(token) <= 4096 && strings.TrimSpace(token) == token && strings.IndexFunc(token, unicode.IsControl) < 0
}

func (s *mobileStore) configureSignal(cfg signalSettings, token string, preserve bool) error {
	reset := cfg == (signalSettings{}) && token == ""
	if !reset && !cfg.valid(token != "") || !validToken(token) {
		return errInvalidRequest
	}
	if err := s.checkUnlocked(); err != nil {
		return err
	}
	// Stage a fresh key before publishing the config. A failed rename leaves
	// the old credential usable, even when rotating at the same URL.
	ctx := context.Background()
	if token != "" {
		ref, err := rendezvous.RandomHex(16)
		if err != nil {
			return errSecretUnavailable
		}
		cfg.TokenRef = ref
		if err := s.secrets.Put(ctx, cfg.secretKey(), []byte(token)); err != nil {
			return err
		}
	}
	signalMu.Lock()
	old, err := s.readSignal()
	if err == nil && preserve && token == "" && old.URL == cfg.URL && old.CertPin == cfg.CertPin {
		cfg.TokenRef = old.TokenRef
	}
	if err == nil {
		err = s.writeJSON(signalFile, cfg)
	}
	signalMu.Unlock()
	if err != nil {
		if token != "" && cfg.TokenRef != "" {
			_ = s.secrets.Delete(ctx, cfg.secretKey())
		}
		return err
	}
	if old.TokenRef != "" && old.TokenRef != cfg.TokenRef {
		_ = s.secrets.Delete(ctx, old.secretKey())
	}
	return nil
}
