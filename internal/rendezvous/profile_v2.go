package rendezvous

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	ProfileVersionV1 = 1
	ProfileVersionV2 = 2

	ICEPolicyAll       = "all"
	ICEPolicyRelayOnly = "relay_only"

	BindingVersionV1Raw       = "v1-raw"
	BindingVersionV2Canonical = "v2-canonical"

	EgressPhysical      = "physical"
	EgressMesh          = "mesh"
	EgressCustomVirtual = "custom_virtual"

	// A V1 listener with no explicit bind address. Only the migration
	// gate may retain this binding. It cannot be activated by import.
	LegacyWildcardBind   = "legacy-wildcard"
	LegacyWildcardBindV4 = "legacy-wildcard-v4"
	LegacyWildcardBindV6 = "legacy-wildcard-v6"
)

// ProfileConfigV2 is the public wire model. The zero value of Profiles or
// Routes is invalid. Only an explicit empty array can disable signaling or
// deny a peer all outbound routes.
type ProfileConfigV2 struct {
	Version          int                     `json:"version"`
	DefaultProfileID string                  `json:"default_profile_id,omitempty"`
	Profiles         []SignalProfileV2       `json:"profiles"`
	PeerPolicies     map[string]PeerPolicyV2 `json:"peer_policies,omitempty"`
}

type SignalProfileV2 struct {
	ID                 string          `json:"id"`
	Name               string          `json:"name"`
	Mode               string          `json:"mode"`
	URL                string          `json:"url,omitempty"`
	TLSPolicy          string          `json:"tls_policy,omitempty"`
	CertPinSHA256      string          `json:"cert_pin_sha256,omitempty"`
	TokenRequired      bool            `json:"token_required,omitempty"`
	Endpoints          []EndpointV2    `json:"endpoints,omitempty"`
	Listeners          []ListenerV2    `json:"listeners,omitempty"`
	MediaPublish       []UDPMappingV2  `json:"media_publish,omitempty"`
	SignalEgress       EgressPolicyV2  `json:"signal_egress"`
	MediaEgress        EgressPolicyV2  `json:"media_egress"`
	ICETransportPolicy string          `json:"ice_transport_policy,omitempty"`
	ICEServers         []ICEServerSpec `json:"ice_servers,omitempty"`

	TokenRef        string `json:"-"`
	TokenBindingVer string `json:"-"`
}

type EndpointV2 struct {
	ID            string `json:"id"`
	Host          string `json:"host"`
	Port          uint16 `json:"port"`
	Transport     string `json:"transport"`
	TLSName       string `json:"tls_name,omitempty"`
	TLSPolicy     string `json:"tls_policy,omitempty"`
	CertPinSHA256 string `json:"cert_pin_sha256,omitempty"`
}

type ListenerV2 struct {
	ID          string `json:"id"`
	Enabled     bool   `json:"enabled"`
	Bind        string `json:"bind"`
	AdapterGUID string `json:"adapter_guid,omitempty"`
	Port        uint16 `json:"port"`
	Transport   string `json:"transport"`
	TLSIdentity string `json:"tls_identity,omitempty"`
}

type UDPMappingV2 struct {
	ID           string `json:"id"`
	AdapterGUID  string `json:"adapter_guid"`
	LocalIP      string `json:"local_ip"`
	LocalPort    uint16 `json:"local_port"`
	ExternalHost string `json:"external_host"`
	ExternalPort uint16 `json:"external_port"`
}

type EgressPolicyV2 struct {
	Class          string   `json:"class"`
	InterfaceIDs   []string `json:"interface_ids,omitempty"`
	InterfaceGlobs []string `json:"interface_globs,omitempty"`
	LocalCIDRs     []string `json:"local_cidrs,omitempty"`
	RemoteCIDRs    []string `json:"remote_cidrs,omitempty"`
	DenyCIDRs      []string `json:"deny_cidrs,omitempty"`
	AllowProxyTUN  bool     `json:"allow_proxy_tun,omitempty"`
}

type PeerPolicyV2 struct {
	Routes         []RouteSpecV2       `json:"routes"`
	AcceptEntries  []InboundAcceptSpec `json:"accept_entries,omitempty"`
	AllowFallback  bool                `json:"allow_fallback"`
	TotalTimeoutMS uint32              `json:"total_timeout_ms,omitempty"`
}

type RouteSpecV2 struct {
	Kind          PathPriority `json:"kind"`
	ProfileID     string       `json:"profile_id"`
	EndpointIDs   []string     `json:"endpoint_ids,omitempty"`
	DialTimeoutMS uint32       `json:"dial_timeout_ms,omitempty"`
}

type InboundAcceptSpec struct {
	ProfileID   string   `json:"profile_id"`
	ListenerIDs []string `json:"listener_ids,omitempty"`
}

type CredentialRefMeta struct {
	Ref            string `json:"ref"`
	BindingVersion string `json:"binding_version"`
}

// LocalProfileV2 belongs only to the protected storage layer. Always pass
// its ProfileConfigV2 to EncodeBundleV2 when exporting.
type LocalProfileV2 struct {
	ProfileConfigV2
	OwnerSubject      string                                  `json:"-"`
	TokenRefs         map[string]CredentialRefMeta            `json:"-"`
	ICECredentialRefs map[string]map[string]CredentialRefMeta `json:"-"`
}

// Only this private wire type can write the storage-specific fields.
type profileFileV2 struct {
	ProfileConfigV2
	OwnerSubject      string                                  `json:"owner_subject,omitempty"`
	TokenRefs         map[string]CredentialRefMeta            `json:"token_refs,omitempty"`
	ICECredentialRefs map[string]map[string]CredentialRefMeta `json:"ice_credential_refs,omitempty"`
}

type ConfigState uint8

const (
	ConfigStateInvalid ConfigState = iota // fail closed on an uninitialized result
	ConfigStateAbsent
	ConfigStateDisabled
	ConfigStateConfigured
)

type ProfileSnapshot struct {
	State ConfigState
	V1    ProfileConfig
	V2    LocalProfileV2
}

// DecodeProfileSnapshot accepts bytes from a single verified file handle.
// An empty file is invalid. Only the store can determine absence.
func DecodeProfileSnapshot(data []byte) (ProfileSnapshot, error) {
	return new(ProfileStore).decodeSnapshot(data)
}

func (s *ProfileStore) decodeSnapshot(data []byte) (ProfileSnapshot, error) {
	var header struct {
		Version int `json:"version"`
	}
	if len(data) > maxProfileBytes || json.Unmarshal(data, &header) != nil {
		return ProfileSnapshot{}, errors.New("profiles: invalid profile file")
	}
	snapshot := ProfileSnapshot{State: ConfigStateConfigured}
	switch header.Version {
	case ProfileVersionV1:
		cfg, err := s.decodeV1(data)
		if err != nil {
			return ProfileSnapshot{}, err
		}
		snapshot.V1 = cfg
		if len(cfg.Profiles) == 0 {
			snapshot.State = ConfigStateDisabled
		}
	case ProfileVersionV2:
		local, err := DecodeLocalProfileV2(data)
		if err != nil {
			return ProfileSnapshot{}, err
		}
		snapshot.V2 = local
		if len(local.Profiles) == 0 {
			snapshot.State = ConfigStateDisabled
		}
	default:
		return ProfileSnapshot{}, errors.New("profiles: unsupported version")
	}
	return snapshot, nil
}

func DecodeLocalProfileV2(data []byte) (LocalProfileV2, error) {
	var local LocalProfileV2
	if err := decodeProfiles(data, (*profileFileV2)(&local)); err != nil {
		return LocalProfileV2{}, err
	}
	if err := local.attachRefs(); err != nil {
		return LocalProfileV2{}, err
	}
	if err := ValidateProfileV2(local.ProfileConfigV2); err != nil {
		return LocalProfileV2{}, err
	}
	return local, nil
}

func (m CredentialRefMeta) valid() bool {
	return fullDeviceID.MatchString(m.Ref) && (m.BindingVersion == BindingVersionV1Raw || m.BindingVersion == BindingVersionV2Canonical)
}

// Recover raw binding versions without canonicalizing a single field in
// the referenced target. Index keys must be exact decimal array indices.
func (local *LocalProfileV2) attachRefs() error {
	invalid := errors.New("profiles: invalid local credential metadata")
	if local.OwnerSubject != "" && !validSetting(local.OwnerSubject) {
		return invalid
	}
	var tokens, groups int
	for i := range local.Profiles {
		p := &local.Profiles[i]
		if meta, ok := local.TokenRefs[p.ID]; ok {
			if !meta.valid() || p.Mode != ModeSignalServer {
				return invalid
			}
			p.TokenRef, p.TokenBindingVer = meta.Ref, meta.BindingVersion
			tokens++
		}
		if refs, ok := local.ICECredentialRefs[p.ID]; ok {
			if len(refs) == 0 {
				return invalid
			}
			for key, meta := range refs {
				j, err := strconv.Atoi(key)
				if err != nil || j < 0 || j >= len(p.ICEServers) || key != strconv.Itoa(j) || !meta.valid() || !p.ICEServers[j].TURN() {
					return invalid
				}
				p.ICEServers[j].CredentialRef = meta.Ref
				p.ICEServers[j].CredentialBindingVer = meta.BindingVersion
			}
			groups++
		}
	}
	if tokens != len(local.TokenRefs) || groups != len(local.ICECredentialRefs) {
		return invalid
	}
	return nil
}

// EncodeLocalProfileV2 accepts explicit storage metadata or runtime refs,
// never conflicting representations. Verify the exact bytes to be committed.
func EncodeLocalProfileV2(local LocalProfileV2) ([]byte, error) {
	if err := ValidateProfileV2(local.ProfileConfigV2); err != nil {
		return nil, err
	}
	tokens := make(map[string]CredentialRefMeta)
	maps.Copy(tokens, local.TokenRefs)
	ice := make(map[string]map[string]CredentialRefMeta)
	for id, refs := range local.ICECredentialRefs {
		ice[id] = maps.Clone(refs)
	}
	for _, p := range local.Profiles {
		if p.TokenRef != "" || p.TokenBindingVer != "" {
			if err := setRef(tokens, p.ID, p.TokenRef, p.TokenBindingVer); err != nil {
				return nil, err
			}
		}
		for j, server := range p.ICEServers {
			if server.CredentialRef == "" && server.CredentialBindingVer == "" {
				continue
			}
			if ice[p.ID] == nil {
				ice[p.ID] = make(map[string]CredentialRefMeta)
			}
			if err := setRef(ice[p.ID], strconv.Itoa(j), server.CredentialRef, server.CredentialBindingVer); err != nil {
				return nil, err
			}
		}
	}
	local.TokenRefs, local.ICECredentialRefs = tokens, ice
	data, err := encodeProfiles(profileFileV2(local))
	if err != nil {
		return nil, err
	}
	if _, err := DecodeLocalProfileV2(data); err != nil {
		return nil, err
	}
	return data, nil
}

func setRef(refs map[string]CredentialRefMeta, key, ref, version string) error {
	m := CredentialRefMeta{Ref: ref, BindingVersion: version}
	if prev, ok := refs[key]; ok && prev != m {
		return errors.New("profiles: conflicting credential references")
	}
	refs[key] = m
	return nil
}

// EncodeBundleV2 does not mutate local credentials or read their values.
func EncodeBundleV2(cfg ProfileConfigV2) ([]byte, error) {
	if err := ValidateProfileV2(cfg); err != nil {
		return nil, err
	}
	cfg.Profiles = slices.Clone(cfg.Profiles)
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		p.TokenRequired = p.TokenRequired || p.TokenRef != ""
		p.ICEServers = slices.Clone(p.ICEServers)
		for j := range p.ICEServers {
			server := &p.ICEServers[j]
			server.CredentialRequired = server.CredentialRequired || server.CredentialRef != ""
		}
		p.Listeners = slices.Clone(p.Listeners)
		for j := range p.Listeners {
			p.Listeners[j].TLSIdentity = ""
		}
	}
	return encodeProfiles(cfg)
}

func DecodeBundleV2(data []byte) (ProfileConfigV2, error) {
	var cfg ProfileConfigV2
	if err := decodeProfiles(data, &cfg); err != nil {
		return ProfileConfigV2{}, err
	}
	if err := ValidateProfileV2(cfg); err != nil {
		return ProfileConfigV2{}, err
	}
	// Import never grants high-risk adapter or legacy wildcard privileges.
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		p.SignalEgress.AllowProxyTUN = false
		p.MediaEgress.AllowProxyTUN = false
		for j, l := range p.Listeners {
			if l.TLSIdentity != "" {
				return ProfileConfigV2{}, errors.New("profiles: local TLS identity in bundle")
			}
			if l.legacyWildcard() {
				p.Listeners[j].Enabled = false
			}
		}
	}
	return cfg, nil
}

var adapterGUIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func adapterKey(id string) string {
	if strings.HasPrefix(id, "{") && strings.HasSuffix(id, "}") {
		id = id[1 : len(id)-1]
	}
	if !adapterGUIDPattern.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
		return ""
	}
	return strings.ToLower(id)
}

func publicText(value string) bool {
	return validSetting(value) && !credentialText.MatchString(value) && !strings.ContainsAny(value, `/\`)
}

func (policy EgressPolicyV2) validate() error {
	invalid := errors.New("profiles: invalid egress policy")
	if len(policy.InterfaceIDs) > 16 {
		return invalid
	}
	seen := make(map[string]bool)
	for _, id := range policy.InterfaceIDs {
		key := adapterKey(id)
		if key == "" || seen[key] {
			return invalid
		}
		seen[key] = true
	}
	for _, glob := range policy.InterfaceGlobs {
		if !publicText(glob) {
			return invalid
		}
	}
	bounded := len(policy.LocalCIDRs) > 0 && len(policy.RemoteCIDRs) > 0
	switch policy.Class {
	case EgressPhysical:
	case EgressMesh:
		// Only the migration path may retain a mesh with no known GUID.
		// Both sides still need address boundaries. A glob alone is inert.
		if len(seen) == 0 && !bounded {
			return invalid
		}
	case EgressCustomVirtual:
		if len(seen) == 0 {
			return invalid
		}
	default:
		return invalid
	}
	if policy.AllowProxyTUN && (len(seen) == 0 || !bounded) {
		return invalid
	}
	for _, cidrs := range [][]string{policy.LocalCIDRs, policy.RemoteCIDRs, policy.DenyCIDRs} {
		if _, err := NewCandidateFilter(CandidatePolicy{AllowedInterfaces: policy.InterfaceGlobs, AllowedCIDRs: cidrs}); err != nil {
			return err
		}
	}
	return nil
}

func validateICEV2(p SignalProfileV2) error {
	if len(p.ICEServers) > 8 {
		return errors.New("profiles: too many ICE servers")
	}
	hasTURN := false
	for _, server := range p.ICEServers {
		if err := server.validate(); err != nil {
			return err
		}
		if server.Username != "" && !publicText(server.Username) {
			return errors.New("profiles: invalid ICE username")
		}
		for _, raw := range server.URLs {
			if strings.HasPrefix(raw, "stuns:") || strings.HasPrefix(raw, "stun:") && strings.HasSuffix(raw, "?transport=tcp") {
				return errors.New("profiles: unsupported STUN transport")
			}
		}
		hasTURN = hasTURN || server.TURN()
	}
	switch p.ICETransportPolicy {
	case "", ICEPolicyAll:
	case ICEPolicyRelayOnly:
		if !hasTURN {
			return errors.New("profiles: relay_only requires TURN")
		}
	default:
		return errors.New("profiles: unsupported ICE transport policy")
	}
	return nil
}

func (ep EndpointV2) validate() error {
	if !validProfileID(ep.ID) || !validEndpointHost(ep.Host) || ep.Port == 0 {
		return errors.New("profiles: invalid endpoint")
	}
	switch ep.Transport {
	case TransportTCP:
		if ep.TLSName != "" || ep.TLSPolicy != "" || ep.CertPinSHA256 != "" {
			return errors.New("profiles: TLS settings on plaintext endpoint")
		}
	case TransportTCPTLS:
		if ep.TLSName != "" && !validEndpointHost(ep.TLSName) {
			return errors.New("profiles: invalid endpoint TLS name")
		}
		if ep.TLSPolicy != "" || ep.CertPinSHA256 != "" {
			return validateProfileTLS(ep.TLSPolicy, ep.CertPinSHA256)
		}
	default:
		return errors.New("profiles: unknown endpoint transport")
	}
	return nil
}

func (l ListenerV2) legacyWildcard() bool {
	return l.Bind == LegacyWildcardBind || l.Bind == LegacyWildcardBindV4 || l.Bind == LegacyWildcardBindV6
}

func (l ListenerV2) validate() error {
	invalid := errors.New("profiles: invalid listener")
	if !validProfileID(l.ID) || l.Port == 0 || l.AdapterGUID != "" && adapterKey(l.AdapterGUID) == "" {
		return invalid
	}
	switch {
	case l.legacyWildcard():
		if l.AdapterGUID != "" {
			return invalid
		}
	case l.Bind == "adapter":
		if l.AdapterGUID == "" {
			return invalid
		}
	default:
		ip, err := netip.ParseAddr(l.Bind)
		if err != nil || ip.Is4In6() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
			return invalid
		}
	}
	switch l.Transport {
	case TransportTCP:
		if l.TLSIdentity != "" {
			return invalid
		}
	case TransportTCPTLS:
		if l.TLSIdentity != "" && !validProfileID(l.TLSIdentity) {
			return invalid
		}
	default:
		return invalid
	}
	return nil
}

type mappingKey struct {
	adapter string
	ip      netip.Addr
	port    uint16
}

func (m UDPMappingV2) validate(used map[mappingKey]bool) error {
	if m.LocalPort != m.ExternalPort {
		return errors.New("udp_port_translation_unsupported")
	}
	ip, err := netip.ParseAddr(m.LocalIP)
	key := mappingKey{adapterKey(m.AdapterGUID), ip, m.LocalPort}
	target := net.JoinHostPort(m.ExternalHost, strconv.Itoa(int(m.ExternalPort)))
	if !validProfileID(m.ID) || key.adapter == "" || err != nil || !ip.IsGlobalUnicast() || ip.Is4In6() || ip.Zone() != "" ||
		m.LocalPort == 0 || !validExternalHint(target) || used[key] {
		return errors.New("profiles: invalid or conflicting UDP mapping")
	}
	used[key] = true
	return nil
}

func (p SignalProfileV2) validate(used map[mappingKey]bool) error {
	if !validProfileID(p.ID) || !publicText(p.Name) {
		return errors.New("invalid profile ID or name")
	}
	switch p.Mode {
	case ModeSignalServer:
		if len(p.Endpoints) != 0 || len(p.Listeners) != 0 {
			return errors.New("direct settings on a signaling server")
		}
		if _, err := parseSignalURL(p.URL, false); err != nil {
			return err
		}
		if err := validateProfileTLS(p.TLSPolicy, p.CertPinSHA256); err != nil {
			return err
		}
	case ModeDirectEndpoint, ModeVirtualMesh:
		if p.URL != "" || p.TLSPolicy != "" || p.CertPinSHA256 != "" || p.TokenRef != "" || p.TokenBindingVer != "" || p.TokenRequired {
			return errors.New("server settings on a direct profile")
		}
		if len(p.Endpoints) == 0 && len(p.Listeners) == 0 {
			return errors.New("missing direct endpoints and listeners")
		}
		if (p.Mode == ModeVirtualMesh) != (p.SignalEgress.Class == EgressMesh) {
			return errors.New("profile mode conflicts with signaling egress")
		}
	default:
		return errors.New("unknown profile mode")
	}
	if err := p.SignalEgress.validate(); err != nil {
		return err
	}
	if err := p.MediaEgress.validate(); err != nil {
		return err
	}
	if err := validateICEV2(p); err != nil {
		return err
	}
	mappings := make(map[string]bool)
	for _, m := range p.MediaPublish {
		if mappings[m.ID] {
			return errors.New("duplicate UDP mapping ID")
		}
		if err := m.validate(used); err != nil {
			return err
		}
		mappings[m.ID] = true
	}
	return nil
}

// ValidateProfileV2 verifies every route, including currently ineligible
// fallbacks. A later change of policy must never activate an invalid target.
func ValidateProfileV2(cfg ProfileConfigV2) error {
	if cfg.Version != ProfileVersionV2 || cfg.Profiles == nil {
		return errors.New("profiles: missing profiles or unsupported version")
	}
	if len(cfg.Profiles) == 0 {
		if cfg.DefaultProfileID != "" || len(cfg.PeerPolicies) != 0 {
			return errors.New("profiles: settings without profiles")
		}
		return nil
	}
	mappings := make(map[mappingKey]bool)
	profiles := make(map[string]routeProfile)
	for i, p := range cfg.Profiles {
		if _, exists := profiles[p.ID]; exists {
			return errors.New("profiles: duplicate profile ID")
		}
		if err := p.validate(mappings); err != nil {
			return fmt.Errorf("profiles[%d]: %w", i, err)
		}
		indexed, err := indexRouteProfile(p)
		if err != nil {
			return fmt.Errorf("profiles[%d]: %w", i, err)
		}
		profiles[p.ID] = indexed
	}
	def, ok := profiles[cfg.DefaultProfileID]
	if !ok {
		return errors.New("profiles: missing default profile")
	}
	if route, ok := defaultRoute(def.profile); ok {
		if err := def.validateRoute(route); err != nil {
			return err
		}
	}
	for peer, policy := range cfg.PeerPolicies {
		if !fullDeviceID.MatchString(peer) {
			return ErrPeerUnknown
		}
		if err := policy.validate(profiles); err != nil {
			return err
		}
	}
	return nil
}

// ValidateProfileV2Transition permits retaining a V1 wildcard listener or
// GUID-less mesh policy only if it already exists unchanged in the trusted
// effective snapshot. New bindings require an explicit local IP or adapter.
func ValidateProfileV2Transition(previous, proposed ProfileConfigV2) error {
	if err := ValidateProfileV2(proposed); err != nil {
		return err
	}
	old := make(map[string]SignalProfileV2)
	for _, p := range previous.Profiles {
		old[p.ID] = p
	}
	inherited := func(before, after EgressPolicyV2) bool {
		return after.Class != EgressMesh || len(after.InterfaceIDs) != 0 || reflect.DeepEqual(before, after)
	}
	for _, p := range proposed.Profiles {
		before := old[p.ID]
		if !inherited(before.SignalEgress, p.SignalEgress) || !inherited(before.MediaEgress, p.MediaEgress) {
			return errors.New("profiles: new mesh policy requires an adapter GUID")
		}
		for _, listener := range p.Listeners {
			if listener.Enabled && listener.legacyWildcard() && !slices.Contains(before.Listeners, listener) {
				return errors.New("profiles: new wildcard listener prohibited")
			}
		}
	}
	return nil
}
