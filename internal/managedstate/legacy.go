package managedstate

import (
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"

	"landremote/internal/rendezvous"
)

const (
	deviceKey      = "device-key.json"
	pairedPeers    = "paired-peers.json"
	pairingPolicy  = "pairing-policy.json"
	historyFile    = "peer-history.json"
	reportFile     = "migration-receipt.json"
	signalProfiles = "signal-profiles.json"
	MaxBatch       = 64 << 20
)

var (
	ErrUnknownAsset = errors.New("migration-unknown-asset")
	ErrJournal      = errors.New("legacy-recovery-required")
	ErrCredential   = errors.New("credential-rebind-required")
	ErrReview       = errors.New("review-required")
)

// Asset names are logical slots, never paths. Custom material is supplied by
// the approved original principal in the corresponding fixed slot.
func AssetLimit(name string) int {
	switch name {
	case deviceKey, "credential-ref":
		return 64 << 10
	case pairedPeers:
		return 16 << 20
	case pairingPolicy, "display-restore-journal.json", "signal-config.json":
		return 256 << 10
	case "sas-policy-journal.json":
		return 16 << 10
	case "super-screen-restore-journal.json", signalProfiles, "direct.crt", "direct.key",
		"controller-ui.json", "controller-local.json", "host-drop-policy.json", "legacy-preference", "legacy-consent":
		return 1 << 20
	case "prefs.json":
		return 8 << 20
	default:
		return 0
	}
}

type AssetSize struct {
	Name        string
	Size        uint64
	FormatLimit uint64 // zero if the format has no smaller limit
}

// ValidateBatch can be called against pinned file sizes before allocating.
func ValidateBatch(sizes []AssetSize) error {
	remaining := uint64(MaxBatch)
	for _, s := range sizes {
		limit := uint64(AssetLimit(s.Name))
		if limit == 0 {
			return ErrUnknownAsset
		}
		if s.FormatLimit != 0 {
			limit = min(limit, s.FormatLimit)
		}
		if s.Size > limit || s.Size > remaining {
			return ErrSize
		}
		remaining -= s.Size
	}
	return nil
}

type SourceFile struct {
	Identity FileIdentity
	Data     []byte
	// ReviewedSHA256 binds separate journal recovery, credential rebind or
	// user-domain handling by the verified owner to these exact bytes.
	ReviewedSHA256 string
}

type LegacySource struct {
	Release string
	Files   map[string]SourceFile
	Alias   *AliasProof
	// Set by trusted preflight after verifying provenance. Without it,
	// historical grants and peers remain suspended.
	TrustedGrants bool
}

func legacyRelease(v string) bool {
	return v == "v0.1.x" || v == "v0.2.0" || v == "v0.2.1"
}

func (s LegacySource) Digest() (string, error) {
	if !legacyRelease(s.Release) {
		return "", ErrInvalid
	}
	sizes := make([]AssetSize, 0, len(s.Files))
	for k, f := range s.Files {
		sizes = append(sizes, AssetSize{k, uint64(len(f.Data)), 0})
	}
	if err := ValidateBatch(sizes); err != nil {
		return "", err
	}
	type entry struct {
		Identity       FileIdentity
		SHA256         string
		ReviewedSHA256 string
	}
	inventory := make(map[string]entry, len(s.Files))
	seen := make(map[FileIdentity]bool)
	for k, f := range s.Files {
		if !f.Identity.valid() || seen[f.Identity] || f.Data == nil {
			return "", ErrInvalid
		}
		seen[f.Identity] = true
		inventory[k] = entry{f.Identity, digest(f.Data), f.ReviewedSHA256}
	}
	data, err := encode(struct {
		Release string
		Files   map[string]entry
		Alias   *AliasProof
		Trusted bool
	}{s.Release, inventory, s.Alias, s.TrustedGrants})
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

// Only public validated network settings may enter this generation. Dedicated
// owner adapters retain user preferences and manage service credential objects.
func (s LegacySource) ancillary() ([]byte, error) {
	for k, f := range s.Files {
		switch k {
		case deviceKey, pairedPeers, pairingPolicy, signalProfiles, "signal-config.json":
			continue
		case "sas-policy-journal.json", "display-restore-journal.json", "super-screen-restore-journal.json":
			if f.ReviewedSHA256 != digest(f.Data) {
				return nil, ErrJournal
			}
		case "direct.crt", "direct.key", "credential-ref":
			if f.ReviewedSHA256 != digest(f.Data) {
				return nil, ErrCredential
			}
		default:
			if f.ReviewedSHA256 != digest(f.Data) {
				return nil, ErrReview
			}
		}
	}
	cert, key := s.Files["direct.crt"].Data, s.Files["direct.key"].Data
	if cert != nil || key != nil {
		if _, err := tls.X509KeyPair(cert, key); err != nil {
			return nil, ErrCredential
		}
	}
	raw := s.Files[signalProfiles].Data
	if legacy := s.Files["signal-config.json"].Data; legacy != nil {
		var cfg rendezvous.SignalConfig
		if json.Unmarshal(legacy, &cfg, json.RejectUnknownMembers(true)) != nil || cfg.URL == "" {
			return nil, ErrInvalid
		}
		if cfg.TokenFile != "" {
			return nil, ErrCredential
		}
		if raw == nil {
			p := rendezvous.SignalProfile{ID: "legacy", Name: "Default", Mode: rendezvous.ModeSignalServer, URL: cfg.URL,
				TLSPolicy: rendezvous.TLSSystemCA, CertPinSHA256: cfg.CertPin}
			if cfg.CertPin != "" {
				p.TLSPolicy = rendezvous.TLSPinnedCert
			}
			var err error
			raw, err = encode(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}})
			if err != nil {
				return nil, err
			}
		}
	}
	if raw == nil {
		return nil, nil
	}
	cfg, missing, err := rendezvous.DecodeBundle(raw)
	if err != nil || len(missing) > 0 {
		return nil, ErrCredential
	}
	return encode(cfg)
}

// ImportLegacy has no filesystem side effects, even for absent or invalid keys.
func ImportLegacy(src LegacySource) (Snapshot, error) {
	hash, err := src.Digest()
	if err != nil {
		return Snapshot{}, err
	}
	key := src.Files[deviceKey].Data
	id, err := rendezvous.DecodeStoredIdentity(key)
	if err != nil {
		return Snapshot{}, err
	}
	pol, report, err := ImportPolicy(src.Files[pairingPolicy].Data, src.Release, src.Alias)
	if err != nil {
		return Snapshot{}, err
	}
	if !src.TrustedGrants {
		row := pol.Policies[ControllerPolicy]
		row.Revoked, row.UnattendedLogin = true, false
		pol.Policies[ControllerPolicy] = row
		report.NeedsReview = true
	}
	signal, err := src.ancillary()
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{
		DeviceID: id.DeviceID, Identity: append([]byte(nil), key...), Policy: pol, Signal: signal,
		Peers:   PeerDocument{Schema, 1, make(map[string]Peer)},
		History: HistoryDocument{Schema, 1, make(map[string]PeerHistory)},
		Receipt: Receipt{Schema: Schema, SourceDigest: hash, Policy: report},
	}
	if raw := src.Files[pairedPeers].Data; raw != nil {
		peers, err := rendezvous.DecodePeerSnapshot(raw)
		if err != nil {
			return Snapshot{}, err
		}
		for k, r := range peers {
			if k == id.DeviceID || r.PairedAt <= 0 {
				return Snapshot{}, fmt.Errorf("peer: %w", ErrInvalid)
			}
			revoked := r.IsRevoked() || r.RevokedEpoch == math.MaxUint64
			s.Peers.Peers[k] = Peer{k, r.PubKey, r.Role, r.Label, r.PairedAt, revoked, r.RevokedEpoch}
			s.History.History[k] = PeerHistory{k, r.RevokedEpoch, 1, false, !src.TrustedGrants || r.RevokedEpoch == math.MaxUint64}
		}
	}
	return s, s.validate()
}
