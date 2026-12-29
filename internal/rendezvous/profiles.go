package rendezvous

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

const (
	ModeSignalServer   = "signal_server"
	ModeDirectEndpoint = "direct_endpoint"
	ModeVirtualMesh    = "virtual_mesh"

	TLSPinnedCert = "pinned_cert"
	TLSSystemCA   = "system_ca"

	TransportTCPTLS = "tcp-tls"
	TransportTCP    = "tcp"

	profileVersion  = ProfileVersionV1
	maxProfileBytes = 1 << 20
)

var (
	ErrNoSignalProfile = errors.New("profiles: no signaling profile configured")
	profileSlug        = regexp.MustCompile(`^[a-z0-9]+([_-][a-z0-9]+)*$`)
	fullDeviceID       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	credentialText     = regexp.MustCompile(`(?i)private key|bearer\s+|(?:token|password|private[_-]?key)\s*[:=]`)
	profilePin         = regexp.MustCompile(`(?i)^(?:sha256:)?(?:[0-9a-f]{64}|[0-9a-f]{2}(?::[0-9a-f]{2}){31})$`)
)

// SignalProfile contains public settings. TokenRef is a local file path or a
// secret-store handle, never the token itself. Only ProfileStore.Save persists
// references. A portable profile can require a token without containing one.
// Names, URL paths and interface patterns are public and travel in bundles.
type SignalProfile struct {
	ICEServers        []ICEServerSpec      `json:"ice_servers,omitempty"`
	ID                string               `json:"id"`
	Name              string               `json:"name"`
	Mode              string               `json:"mode"`
	URL               string               `json:"url,omitempty"`
	TLSPolicy         string               `json:"tls_policy,omitempty"`
	CertPinSHA256     string               `json:"cert_pin_sha256,omitempty"`
	TokenRef          string               `json:"-"`
	TokenRequired     bool                 `json:"token_required,omitempty"`
	ListenPort        int                  `json:"listen_port,omitempty"`
	Endpoints         []DirectEndpointSpec `json:"endpoints,omitempty"`
	AllowedInterfaces []string             `json:"allowed_interfaces,omitempty"`
	AllowedCIDRs      []string             `json:"allowed_cidrs,omitempty"`
	AllowProxyTUN     bool                 `json:"allow_proxy_tun,omitempty"`
}

// ICEServerSpec groups URLs sharing a single authentication policy.
// Only the local profile file may refer to a protected TURN password.
type ICEServerSpec struct {
	URLs                 []string `json:"urls"`
	Username             string   `json:"username,omitempty"`
	CredentialRef        string   `json:"-"`
	CredentialBindingVer string   `json:"-"`
	CredentialRequired   bool     `json:"credential_required,omitempty"`
}

func (s ICEServerSpec) TURN() bool {
	return len(s.URLs) > 0 && (strings.HasPrefix(s.URLs[0], "turn:") || strings.HasPrefix(s.URLs[0], "turns:"))
}

func (s ICEServerSpec) validate() error {
	invalid := errors.New("invalid ICE server")
	if len(s.URLs) == 0 || len(s.URLs) > 4 {
		return invalid
	}
	for _, raw := range s.URLs {
		scheme, rest, ok := strings.Cut(raw, ":")
		turn := scheme == "turn" || scheme == "turns"
		if !ok || (!turn && scheme != "stun" && scheme != "stuns") || turn != s.TURN() {
			return invalid
		}
		authority, q, query := strings.Cut(rest, "?")
		if query && q != "transport=udp" && q != "transport=tcp" {
			return invalid
		}
		host := authority
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
			if !strings.Contains(host, ":") {
				return invalid
			}
		} else if strings.Contains(host, ":") {
			h, port, err := net.SplitHostPort(authority)
			if err != nil || !validEndpointPort(port) || net.JoinHostPort(h, port) != authority {
				return invalid
			}
			host = h
		}
		if !validEndpointHost(host) {
			return invalid
		}
	}
	if s.Username != "" && (!s.TURN() || len(s.Username) > 512 || !validSetting(s.Username) || credentialText.MatchString(s.Username)) ||
		(s.CredentialRequired || s.CredentialRef != "") && s.Username == "" ||
		s.CredentialRef != "" && !validSetting(s.CredentialRef) {
		return invalid
	}
	return nil
}

type DirectEndpointSpec struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Transport    string `json:"transport"`
	ExternalHint string `json:"external_hint,omitempty"`
}

type PathPriority string

const (
	PathDirectLAN      PathPriority = "direct_lan"
	PathVirtualMesh    PathPriority = "virtual_mesh"
	PathTunnelEndpoint PathPriority = "tunnel_endpoint"
	PathSignalServer   PathPriority = "signal_server"
)

type PeerConnectPolicy struct {
	Paths          []PathPriority `json:"paths,omitempty"`
	BoundProfileID string         `json:"bound_profile_id,omitempty"`
	AllowFallback  bool           `json:"allow_fallback"`
}

// ProfileConfig keys policies by full paired DeviceID, never an IP or prefix.
type ProfileConfig struct {
	Version          int                          `json:"version"`
	DefaultProfileID string                       `json:"default_profile_id,omitempty"`
	Profiles         []SignalProfile              `json:"profiles"`
	PeerPolicies     map[string]PeerConnectPolicy `json:"peer_policies,omitempty"`
}

// The extra, local-only field is deliberately absent from the import schema.
// A bundle cannot trick a recipient into reading a file or secret by name.
type profileFile struct {
	ProfileConfig
	ICECredentialRefs map[string]map[string]string `json:"ice_credential_refs,omitempty"`
	TokenRefs         map[string]string            `json:"token_refs,omitempty"`
}

// ProfileStore writes whole snapshots. It never rewrites signal-config.json.
type ProfileStore struct {
	mu                      sync.RWMutex
	stateDir                string
	AllowInsecureWSForTests bool `json:"-"`
}

func NewProfileStore(stateDir string) *ProfileStore {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	return &ProfileStore{stateDir: stateDir}
}

func (s *ProfileStore) path() string {
	return filepath.Join(s.stateDir, "signal-profiles.json")
}

func (s *ProfileStore) Load() (ProfileConfig, error) {
	snapshot, err := s.LoadSnapshot()
	if err != nil {
		return ProfileConfig{}, err
	}
	if snapshot.State == ConfigStateAbsent {
		return ProfileConfig{Version: profileVersion, Profiles: []SignalProfile{}}, nil
	}
	// The old runtime cannot express V2 permissions. Never project these
	// into an empty V1 config, which would silently re-enable legacy fallback.
	if snapshot.State == ConfigStateDisabled {
		return ProfileConfig{}, ErrNoSignalProfile
	}
	if snapshot.V1.Version != ProfileVersionV1 {
		return ProfileConfig{}, errors.New("profiles: requires V2 runtime")
	}
	return snapshot.V1, nil
}

type profileReader func(dir, name string, limit int) ([]byte, error)

var processProfileReader atomic.Pointer[profileReader]

// RegisterProfileReader installs the process's protected-store reader at
// startup. Only a missing file may return os.ErrNotExist. An unreadable or
// untrusted object must fail closed, including for older Load callers.
func RegisterProfileReader(read func(dir, name string, limit int) ([]byte, error)) {
	r := profileReader(read)
	if read == nil || !processProfileReader.CompareAndSwap(nil, &r) {
		panic("profiles: invalid or duplicate reader registration")
	}
}

func (s *ProfileStore) readProfiles() ([]byte, error) {
	if read := processProfileReader.Load(); read != nil {
		return (*read)(s.stateDir, filepath.Base(s.path()), maxProfileBytes)
	}
	info, err := os.Lstat(s.path())
	if err != nil {
		return nil, err
	}
	invalid := errors.New("profiles: invalid or changed file object")
	if !info.Mode().IsRegular() {
		return nil, invalid
	}
	f, err := os.Open(s.path())
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, invalid
	}
	return io.ReadAll(io.LimitReader(f, maxProfileBytes+1))
}

func (s *ProfileStore) LoadSnapshot() (ProfileSnapshot, error) {
	// Keep a concurrent Save from replacing a file while Windows has an
	// open handle to it. Separate processes still see whole snapshots.
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, err := s.readProfiles()
	if errors.Is(err, os.ErrNotExist) {
		return ProfileSnapshot{State: ConfigStateAbsent}, nil
	}
	if err != nil {
		return ProfileSnapshot{State: ConfigStateInvalid}, err
	}
	return s.decodeSnapshot(data)
}

// DecodeProfileV1 decodes a complete local V1 file, preserving raw credential
// bindings. This does not perform legacy resolution or modify the file.
func DecodeProfileV1(data []byte) (ProfileConfig, error) {
	return new(ProfileStore).decodeV1(data)
}

func (s *ProfileStore) decodeV1(data []byte) (ProfileConfig, error) {
	var local profileFile
	if err := decodeProfiles(data, &local); err != nil {
		return ProfileConfig{}, err
	}
	for i, p := range local.Profiles {
		if refs, ok := local.ICECredentialRefs[p.ID]; ok {
			for j := range p.ICEServers {
				key := fmt.Sprint(j)
				if ref, ok := refs[key]; ok {
					if ref == "" {
						return ProfileConfig{}, errors.New("profiles: empty ICE reference")
					}
					p.ICEServers[j].CredentialRef = ref
					delete(refs, key)
				}
			}
			if len(refs) != 0 {
				return ProfileConfig{}, errors.New("profiles: orphan ICE reference")
			}
			delete(local.ICECredentialRefs, p.ID)
		}
		if ref, ok := local.TokenRefs[p.ID]; ok {
			if ref == "" {
				return ProfileConfig{}, errors.New("profiles: empty credential reference")
			}
			local.Profiles[i].TokenRef = ref
			delete(local.TokenRefs, p.ID)
		}
	}
	if len(local.ICECredentialRefs) != 0 || len(local.TokenRefs) != 0 {
		return ProfileConfig{}, errors.New("profiles: orphan credential reference")
	}
	if err := s.validate(local.ProfileConfig); err != nil {
		return ProfileConfig{}, err
	}
	return local.ProfileConfig, nil
}

func (s *ProfileStore) Save(cfg ProfileConfig) error {
	data, err := s.encodeV1(cfg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, err := s.readProfiles()
	if errors.Is(err, os.ErrNotExist) {
		// The zero-value V1 initializer historically requested legacy settings.
		// Keep a missing store absent instead of creating a disabled file.
		if cfg.Version == 0 && cfg.Profiles == nil {
			return nil
		}
	} else if err != nil {
		return err
	} else if _, err := s.decodeV1(prior); err != nil {
		return errors.New("profiles: V1 writer cannot replace V2 or invalid settings")
	}
	return writeFileAtomic(s.path(), data, 0600)
}

func EncodeProfileV1(cfg ProfileConfig) ([]byte, error) {
	return new(ProfileStore).encodeV1(cfg)
}

func (s *ProfileStore) encodeV1(cfg ProfileConfig) ([]byte, error) {
	if cfg.Version == 0 {
		cfg.Version = profileVersion
	}
	if cfg.Profiles == nil {
		cfg.Profiles = []SignalProfile{}
	}
	if err := s.validate(cfg); err != nil {
		return nil, err
	}
	local := profileFile{ProfileConfig: cfg, ICECredentialRefs: make(map[string]map[string]string), TokenRefs: make(map[string]string)}
	for _, p := range cfg.Profiles {
		if p.TokenRef != "" {
			local.TokenRefs[p.ID] = p.TokenRef
		}
		for j, server := range p.ICEServers {
			if server.CredentialRef != "" {
				if local.ICECredentialRefs[p.ID] == nil {
					local.ICECredentialRefs[p.ID] = make(map[string]string)
				}
				local.ICECredentialRefs[p.ID][fmt.Sprint(j)] = server.CredentialRef
			}
		}
	}
	return encodeProfiles(local)
}

// ExportRedacted never reads the referenced secrets. The public schema has
// no token, token reference, identity, or private key fields.
func (s *ProfileStore) ExportRedacted() ([]byte, error) {
	snapshot, err := s.LoadSnapshot()
	if err != nil {
		return nil, err
	}
	if snapshot.V2.Version == ProfileVersionV2 {
		return EncodeBundleV2(snapshot.V2.ProfileConfigV2)
	}
	cfg := snapshot.V1
	if snapshot.State == ConfigStateAbsent {
		cfg = ProfileConfig{Version: profileVersion, Profiles: []SignalProfile{}}
	}
	for i, p := range cfg.Profiles {
		if p.TokenRef != "" {
			cfg.Profiles[i].TokenRequired = true
		}
		for j, server := range p.ICEServers {
			if server.CredentialRef != "" {
				p.ICEServers[j].CredentialRequired = true
			}
		}
	}
	return encodeProfiles(cfg)
}

// ImportBundle validates and replaces the complete profile snapshot. The
// returned IDs need local credentials before use. No existing refs are reused
// for a potentially different server with the same ID.
func (s *ProfileStore) ImportBundle(data []byte) ([]string, error) {
	cfg, missing, err := s.decodeBundle(data)
	if err != nil {
		return nil, err
	}
	if err := s.Save(cfg); err != nil {
		return nil, err
	}
	return missing, nil
}

// DecodeBundle validates a portable snapshot without reading or writing local state.
func DecodeBundle(data []byte) (ProfileConfig, []string, error) {
	return new(ProfileStore).decodeBundle(data)
}

func (s *ProfileStore) decodeBundle(data []byte) (ProfileConfig, []string, error) {
	var cfg ProfileConfig
	if err := decodeProfiles(data, &cfg); err != nil {
		return ProfileConfig{}, nil, err
	}
	if err := s.validate(cfg); err != nil {
		return ProfileConfig{}, nil, err
	}
	if _, err := encodeProfiles(cfg); err != nil {
		return ProfileConfig{}, nil, err
	}
	var missing []string
	for _, p := range cfg.Profiles {
		required := p.TokenRequired
		for _, server := range p.ICEServers {
			required = required || server.CredentialRequired
		}
		if required {
			missing = append(missing, p.ID)
		}
	}
	return cfg, missing, nil
}

// ResolvePeer returns the selected profile and effective path order. An
// unbound peer uses the default. Losing an explicit binding requires opt-in
// fallback. No custom profiles means the existing single-profile settings apply.
func (s *ProfileStore) ResolvePeer(peerDeviceID string) (SignalProfile, PeerConnectPolicy, error) {
	var policy PeerConnectPolicy
	if !fullDeviceID.MatchString(peerDeviceID) {
		return SignalProfile{}, policy, ErrPeerUnknown
	}
	cfg, err := s.Load()
	if err != nil {
		return SignalProfile{}, policy, err
	}
	if len(cfg.Profiles) == 0 {
		legacy, err := LoadSignalConfig(s.stateDir)
		if err != nil {
			return SignalProfile{}, policy, err
		}
		if legacy.URL == "" {
			return SignalProfile{}, policy, ErrNoSignalProfile
		}
		p := SignalProfile{ID: "legacy", Name: "Default", Mode: ModeSignalServer,
			URL: legacy.URL, TLSPolicy: TLSSystemCA, CertPinSHA256: legacy.CertPin, TokenRef: legacy.TokenFile}
		if p.CertPinSHA256 != "" {
			p.TLSPolicy = TLSPinnedCert
		}
		if err := s.validateProfile(p); err != nil {
			return SignalProfile{}, policy, err
		}
		return p, policy, nil
	}
	policy = cfg.PeerPolicies[peerDeviceID]
	if !policy.AllowFallback && len(policy.Paths) > 1 {
		policy.Paths = policy.Paths[:1:1]
	}
	var defaultProfile SignalProfile
	for _, p := range cfg.Profiles {
		if p.ID == policy.BoundProfileID {
			return p, policy, nil
		}
		if p.ID == cfg.DefaultProfileID {
			defaultProfile = p
		}
	}
	return defaultProfile, policy, nil
}

func validProfileID(id string) bool {
	return len(id) <= 64 && profileSlug.MatchString(id)
}

func (s *ProfileStore) validate(cfg ProfileConfig) error {
	if cfg.Version != profileVersion || cfg.Profiles == nil {
		return errors.New("profiles: missing profiles or unsupported version")
	}
	ids := make(map[string]bool)
	for i, p := range cfg.Profiles {
		if err := s.validateProfile(p); err != nil {
			return fmt.Errorf("profiles[%d]: %w", i, err)
		}
		if ids[p.ID] {
			return errors.New("profiles: duplicate ID")
		}
		ids[p.ID] = true
	}
	if len(ids) == 0 {
		if cfg.DefaultProfileID != "" || len(cfg.PeerPolicies) > 0 {
			return errors.New("profiles: settings without profiles")
		}
		return nil
	}
	if !ids[cfg.DefaultProfileID] {
		return errors.New("profiles: missing default profile")
	}
	for peer, policy := range cfg.PeerPolicies {
		if !fullDeviceID.MatchString(peer) {
			return errors.New("profiles: invalid peer ID")
		}
		if id := policy.BoundProfileID; id != "" && (!validProfileID(id) || !ids[id] && !policy.AllowFallback) {
			return errors.New("profiles: invalid bound ID")
		}
		seen := make(map[PathPriority]bool)
		for _, path := range policy.Paths {
			switch path {
			case PathDirectLAN, PathVirtualMesh, PathTunnelEndpoint, PathSignalServer:
			default:
				return errors.New("profiles: unknown path")
			}
			if seen[path] {
				return errors.New("profiles: duplicate path")
			}
			seen[path] = true
		}
	}
	return nil
}

func validSetting(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && utf8.ValidString(s) &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

func (s *ProfileStore) validateProfile(p SignalProfile) error {
	if !validProfileID(p.ID) || !validSetting(p.Name) || credentialText.MatchString(p.Name) {
		return errors.New("invalid profile ID or name")
	}
	if len(p.ICEServers) > 8 {
		return errors.New("too many ICE servers")
	}
	for _, server := range p.ICEServers {
		if err := server.validate(); err != nil {
			return err
		}
	}
	switch p.Mode {
	case ModeSignalServer:
		if len(p.Endpoints) != 0 || p.ListenPort != 0 {
			return errors.New("direct settings on a signaling server")
		}
		if p.TokenRef != "" && (!validSetting(p.TokenRef) || strings.Contains(strings.ToUpper(p.TokenRef), "PRIVATE KEY")) {
			return errors.New("invalid token reference")
		}
		if _, err := parseSignalURL(p.URL, s.AllowInsecureWSForTests); err != nil {
			return err
		}
		if err := validateProfileTLS(p.TLSPolicy, p.CertPinSHA256); err != nil {
			return err
		}
	case ModeDirectEndpoint, ModeVirtualMesh:
		if p.URL != "" || p.TLSPolicy != "" || p.CertPinSHA256 != "" || p.TokenRef != "" || p.TokenRequired {
			return errors.New("server settings on a direct profile")
		}
		if p.ListenPort < 0 || p.ListenPort > 65535 {
			return errors.New("invalid listen port")
		}
		if len(p.Endpoints) == 0 {
			return errors.New("missing direct endpoints")
		}
		for _, ep := range p.Endpoints {
			if err := ep.validate(); err != nil {
				return err
			}
		}
	default:
		return errors.New("unknown profile mode")
	}
	for _, pattern := range p.AllowedInterfaces {
		if credentialText.MatchString(pattern) {
			return errors.New("invalid interface pattern")
		}
	}
	_, err := NewCandidateFilter(CandidatePolicy{AllowedInterfaces: p.AllowedInterfaces,
		AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN})
	return err
}

func (ep DirectEndpointSpec) validate() error {
	if !validEndpointHost(ep.Host) || ep.Port < 1 || ep.Port > 65535 ||
		(ep.Transport != TransportTCP && ep.Transport != TransportTCPTLS) ||
		(ep.ExternalHint != "" && !validExternalHint(ep.ExternalHint)) {
		return errors.New("invalid direct endpoint")
	}
	return nil
}

// ValidSignalURL applies the production WSS profile rules before dialing.
func ValidSignalURL(raw string) bool {
	_, err := parseSignalURL(raw, false)
	return err == nil
}

func parseSignalURL(raw string, allowInsecureWS bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "wss" && !(allowInsecureWS && u.Scheme == "ws")) ||
		u.User != nil || strings.ContainsAny(raw, "?#") || !validEndpointHost(u.Hostname()) ||
		(u.Port() != "" && !validEndpointPort(u.Port())) || !validSetting(raw) ||
		strings.ContainsAny(u.Path, "?#\\") || credentialText.MatchString(u.Path) || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
		return nil, errors.New("profiles: expected a public WebSocket URL without credentials, query or fragment")
	}
	host := u.Hostname()
	if u.Port() != "" {
		host = net.JoinHostPort(host, u.Port())
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if u.Host != host {
		return nil, errors.New("profiles: malformed WebSocket authority")
	}
	return u, nil
}

func validateProfileTLS(policy, pin string) error {
	switch policy {
	case TLSPinnedCert:
		if !profilePin.MatchString(pin) {
			return errors.New("profiles: invalid SHA-256 certificate pin")
		}
		return nil
	case TLSSystemCA:
		if pin == "" {
			return nil
		}
	}
	return errors.New("profiles: conflicting or unknown TLS policy")
}

func encodeProfiles(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil || len(data) >= maxProfileBytes {
		return nil, errors.New("profiles: invalid or oversized configuration")
	}
	return append(data, '\n'), nil
}

// encoding/json alone accepts duplicate keys, case-insensitive field aliases
// and null scalars. Reject ambiguity before decoding security settings.
func decodeProfiles(data []byte, dst any) error {
	invalid := errors.New("profiles: invalid JSON schema")
	if len(data) > maxProfileBytes || !utf8.Valid(data) || !json.Valid(data) {
		return invalid
	}
	if !validProfileJSON(json.NewDecoder(bytes.NewReader(data)), 0) {
		return invalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return invalid
	}
	return nil
}

func validProfileJSON(d *json.Decoder, depth int) bool {
	token, err := d.Token()
	if err != nil || token == nil || depth > 10 {
		return false
	}
	switch token {
	case json.Delim('{'):
		keys := make(map[string]bool)
		for d.More() {
			key, _ := d.Token()
			k, ok := key.(string)
			// JSON field matching also folds non-ASCII letters (e.g. ſ to S).
			if !ok || keys[k] || strings.Trim(k, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" || !validProfileJSON(d, depth+1) {
				return false
			}
			keys[k] = true
		}
	case json.Delim('['):
		for d.More() {
			if !validProfileJSON(d, depth+1) {
				return false
			}
		}
	default:
		return true
	}
	_, err = d.Token()
	return err == nil
}
