package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"landremote/internal/rendezvous"
)

// MigrationOptions projects runtime inputs only. File names, certificates,
// token contents and private peer material are never part of the report.
type MigrationOptions struct {
	SignalURL, CertPin, DirectListen   string
	TokenFile, DirectTLS, OutboundOnly bool
	Adapters                           []MigrationAdapter
	// Unreadable optional WSS credentials make that secondary inactive in V1.
	UnavailableWSS map[string]bool
}

type MigrationAdapter struct {
	GUID string
	rendezvous.Candidate
}

type MigrationWarning struct {
	Code, ProfileID, PeerID, EntryID string
	ReviewDigest                     string
}

type SignalMigration struct {
	Local                 rendezvous.LocalProfileV2 `json:"-"`
	Warnings, Differences []MigrationWarning
	Before, After         EffectiveSignalSnapshot
}

type effectiveListener struct {
	ProfileID string
	Listener  rendezvous.ListenerV2
}

type EffectiveSignalSnapshot struct {
	DefaultProfileID string
	Listeners        []effectiveListener
	WSS              map[string]string
	Policies         map[string]rendezvous.PeerPolicyV2
	// Compare destinations and network restrictions, not just profile IDs.
	targets  map[string][32]byte
	v1       rendezvous.ProfileConfig
	warnings []MigrationWarning
	publish  map[string][]rendezvous.UDPMappingV2
}

func newSignalSnapshot(id string) EffectiveSignalSnapshot {
	return EffectiveSignalSnapshot{
		DefaultProfileID: id, WSS: make(map[string]string), Policies: make(map[string]rendezvous.PeerPolicyV2),
		targets: make(map[string][32]byte), publish: make(map[string][]rendezvous.UDPMappingV2),
	}
}

func (s *EffectiveSignalSnapshot) recordTarget(p rendezvous.SignalProfileV2) {
	// The listener projection below independently checks scope, TLS and port.
	p.Name, p.Listeners = "", nil
	if p.CertPinSHA256 != "" {
		if pin, err := rendezvous.NormalizePin(p.CertPinSHA256); err == nil {
			p.CertPinSHA256 = fmt.Sprintf("%x", pin)
		}
	}
	p.ICEServers = slices.Clone(p.ICEServers)
	for j, server := range p.ICEServers {
		if server.TURN() {
			p.ICEServers[j].URLs = canonicalTURN(server)
		}
	}
	b, _ := json.Marshal(p)
	s.targets[p.ID] = sha256.Sum256(b)
}

// MigrateSignalV1 is a read-only preview. Any edited candidate must go
// through ComputeEffectiveV2 and the gate again before committing.
func MigrateSignalV1(raw []byte, peers []rendezvous.PeerRecord, opt MigrationOptions) (SignalMigration, error) {
	var m SignalMigration
	var err error
	m.Before, err = ComputeEffectiveV1(raw, peers, opt)
	if err != nil {
		return m, err
	}
	m.Local, m.Warnings, err = TranslateV1ToV2(m.Before)
	if err != nil {
		return m, err
	}
	m.After, err = ComputeEffectiveV2(m.Local.ProfileConfigV2, peers)
	if err != nil {
		return m, err
	}
	m.Differences = MigrationDiffGate(m.Before, m.After)
	return m, nil
}

// Explicit URLs in the legacy runtime replaced all routing decisions.
// Keep the inactive definitions for review, never reconnect to them.
// A changed URL or pin cannot inherit an enrollment credential.
func applyMigrationCLI(cfg *rendezvous.ProfileConfig, opt MigrationOptions) {
	url, pin := strings.TrimSpace(opt.SignalURL), strings.TrimSpace(opt.CertPin)
	primary := peerProfile(*cfg, "")
	if url != "" {
		cfg.PeerPolicies = nil
		if url != primary.URL {
			p := rendezvous.SignalProfile{ID: unusedProfileID(*cfg, "override"), Name: "CLI override",
				Mode: rendezvous.ModeSignalServer, URL: url, TLSPolicy: rendezvous.TLSSystemCA,
				AllowedInterfaces: primary.AllowedInterfaces, AllowedCIDRs: primary.AllowedCIDRs}
			cfg.Profiles = append(cfg.Profiles, p)
			cfg.DefaultProfileID = p.ID
		}
	}
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		if p.ID != cfg.DefaultProfileID || p.Mode != rendezvous.ModeSignalServer {
			continue
		}
		if opt.TokenFile || pin != "" && pin != p.CertPinSHA256 {
			p.TokenRef = ""
			p.TokenRequired = p.TokenRequired || opt.TokenFile
		}
		if pin != "" {
			p.CertPinSHA256, p.TLSPolicy = pin, rendezvous.TLSPinnedCert
		}
	}
}

func unusedProfileID(cfg rendezvous.ProfileConfig, base string) string {
	id := base
	for i := 1; findSignal(cfg, id).ID != ""; i++ {
		id = base + "-" + strconv.Itoa(i)
	}
	return id
}

// Store.List is ordered by DeviceID. Never derive a listener from a revoked
// peer, a remembered address or the caller's map iteration order.
func migrationPeers(peers []rendezvous.PeerRecord) (map[string]string, error) {
	roles := make(map[string]string)
	for _, p := range peers {
		if p.IsRevoked() {
			continue
		}
		if roles[p.DeviceID] != "" || p.Role != rendezvous.RoleHost && p.Role != rendezvous.RoleController {
			return nil, rendezvous.ErrPeerUnknown
		}
		roles[p.DeviceID] = p.Role
	}
	return roles, nil
}

func legacyListener(p rendezvous.SignalProfile, bind string, port int, cliTLS bool) rendezvous.ListenerV2 {
	l := rendezvous.ListenerV2{ID: "legacy", Bind: bind, Port: uint16(port), Transport: rendezvous.TransportTCP}
	if cliTLS || len(p.Endpoints) > 0 && p.Endpoints[0].Transport == rendezvous.TransportTCPTLS {
		l.Transport, l.TLSIdentity = rendezvous.TransportTCPTLS, "legacy-direct"
		if cliTLS {
			l.TLSIdentity = "cli-direct"
		}
	}
	return l
}

func activeV1Listener(cfg rendezvous.ProfileConfig, roles map[string]string, opt MigrationOptions) ([]effectiveListener, error) {
	p := peerProfile(cfg, "")
	bind, port := rendezvous.LegacyWildcardBind, p.ListenPort
	switch {
	case opt.DirectListen != "":
		host, raw, err := net.SplitHostPort(opt.DirectListen)
		n, e := strconv.ParseUint(raw, 10, 16)
		if err != nil || e != nil || n == 0 {
			return nil, errDirectListen
		}
		if host != "" {
			bind = host
			if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() {
				bind = rendezvous.LegacyWildcardBindV6
				if ip.Is4() {
					bind = rendezvous.LegacyWildcardBindV4
				}
			}
		}
		port = int(n)
		if !directMode(p) {
			p.ID = unusedProfileID(cfg, "cli-listener")
		}
	case opt.OutboundOnly:
		return nil, nil
	case port == 0:
		for _, id := range slices.Sorted(maps.Keys(roles)) {
			if roles[id] != rendezvous.RoleController {
				continue
			}
			bound := peerProfile(cfg, id)
			if !directMode(bound) {
				continue
			}
			p, port = bound, bound.ListenPort
			if port == 0 {
				if len(bound.Endpoints) == 0 {
					return nil, errDirectListen
				}
				port = bound.Endpoints[0].Port
			}
			break
		}
	}
	if port == 0 {
		return nil, nil
	}
	l := legacyListener(p, bind, port, opt.DirectTLS)
	l.Enabled = true
	return []effectiveListener{{ProfileID: p.ID, Listener: l}}, nil
}

func cliListenerProfile(active effectiveListener) rendezvous.SignalProfileV2 {
	physical := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
	return rendezvous.SignalProfileV2{ID: active.ProfileID, Name: "CLI listener", Mode: rendezvous.ModeDirectEndpoint,
		Listeners: []rendezvous.ListenerV2{active.Listener}, SignalEgress: physical, MediaEgress: physical}
}

func ComputeEffectiveV1(raw []byte, peers []rendezvous.PeerRecord, opt MigrationOptions) (EffectiveSignalSnapshot, error) {
	cfg, err := rendezvous.DecodeProfileV1(raw)
	if err != nil {
		return EffectiveSignalSnapshot{}, err
	}
	roles, err := migrationPeers(peers)
	if err != nil {
		return EffectiveSignalSnapshot{}, err
	}
	cfg = reconcileBuiltinProfile(cfg)
	applyMigrationCLI(&cfg, opt)
	s := newSignalSnapshot(cfg.DefaultProfileID)
	s.v1 = cfg
	s.Listeners, err = activeV1Listener(cfg, roles, opt)
	if err != nil {
		return EffectiveSignalSnapshot{}, err
	}
	for _, active := range s.Listeners {
		if findSignal(cfg, active.ProfileID).ID == "" {
			s.recordTarget(cliListenerProfile(active))
			if s.DefaultProfileID == "" {
				s.DefaultProfileID = active.ProfileID
			}
		}
	}
	fallback, required := runtimeProfiles(cfg)
	for _, p := range cfg.Profiles {
		if p.Mode != rendezvous.ModeSignalServer || !required[p.ID] {
			continue
		}
		_, builtin := builtinTokenFor(p)
		if p.ID != cfg.DefaultProfileID && (p.TokenRequired && p.TokenRef == "" && !builtin || opt.UnavailableWSS[p.ID]) {
			s.warnings = append(s.warnings, MigrationWarning{Code: "secondary_wss_unavailable", ProfileID: p.ID})
			continue
		}
		s.WSS[p.ID] = p.URL
	}
	// runtimeProfiles also accounts for existing bindings before the peer
	// store is loaded. A policy never confers a pairing or un-revokes a peer.
	for id := range cfg.PeerPolicies {
		if _, ok := roles[id]; !ok {
			roles[id] = ""
		}
	}
	hostProfiles := make(map[string]bool)
	for _, id := range slices.Sorted(maps.Keys(roles)) {
		if len(cfg.Profiles) == 0 && len(s.Listeners) == 0 {
			break
		}
		p := peerProfile(cfg, id)
		policy := cfg.PeerPolicies[id]
		if policy.BoundProfileID != "" && p.ID != policy.BoundProfileID {
			s.warnings = append(s.warnings, MigrationWarning{Code: "dangling_bound_profile_resolved", ProfileID: p.ID, PeerID: id})
		}
		plan := rendezvous.PeerPolicyV2{Routes: []rendezvous.RouteSpecV2{}, AllowFallback: policy.AllowFallback, TotalTimeoutMS: 6000}
		server := p.ID
		if directMode(p) {
			kind := rendezvous.PathDirectLAN
			if p.Mode == rendezvous.ModeVirtualMesh {
				kind = rendezvous.PathVirtualMesh
			}
			route := rendezvous.RouteSpecV2{Kind: kind, ProfileID: p.ID, DialTimeoutMS: 4000}
			for j := range p.Endpoints {
				route.EndpointIDs = append(route.EndpointIDs, endpointMigrationID(j))
			}
			plan.Routes = append(plan.Routes, route)
			server = ""
			if policy.AllowFallback {
				server = fallback
			}
		}
		if s.WSS[server] != "" {
			plan.Routes = append(plan.Routes, rendezvous.RouteSpecV2{Kind: rendezvous.PathSignalServer, ProfileID: server})
			plan.AcceptEntries = append(plan.AcceptEntries, rendezvous.InboundAcceptSpec{ProfileID: server})
		}
		if roles[id] == "" {
			// A stale policy could have kept a WSS connection subscribed,
			// but cannot authorize a new outbound route. Inbound delivery
			// still requires a currently paired peer with the right role.
			plan.Routes = []rendezvous.RouteSpecV2{}
			plan.AllowFallback = false
			s.warnings = append(s.warnings, MigrationWarning{Code: "inactive_peer_outbound_disabled", ProfileID: p.ID, PeerID: id})
		}
		if roles[id] == rendezvous.RoleController {
			hostProfiles[p.ID] = true
			for _, active := range s.Listeners {
				plan.AcceptEntries = append(plan.AcceptEntries, rendezvous.InboundAcceptSpec{ProfileID: active.ProfileID, ListenerIDs: []string{active.Listener.ID}})
			}
		}
		// Paths were display preferences only. No entry may select another
		// endpoint or WSS profile in the absence of a real V1 binding.
		for _, kind := range policy.Paths {
			if !slices.ContainsFunc(plan.Routes, func(r rendezvous.RouteSpecV2) bool { return r.Kind == kind }) {
				s.warnings = append(s.warnings, MigrationWarning{Code: "dormant_path_ignored", ProfileID: p.ID, PeerID: id, EntryID: string(kind)})
			}
		}
		s.Policies[id] = plan
	}
	for _, p := range cfg.Profiles {
		for _, ep := range p.Endpoints {
			if ep.ExternalHint == "" {
				continue
			}
			code := "external_hint_disabled"
			if mapping, ok := legacyPublication(p, ep.ExternalHint, opt.Adapters); ok && hostProfiles[p.ID] {
				s.publish[p.ID] = []rendezvous.UDPMappingV2{mapping}
				code = "adapter_guid_needs_confirmation"
			}
			s.warnings = append(s.warnings, MigrationWarning{Code: code, ProfileID: p.ID})
			break // profileFilter only ever used the first non-empty hint.
		}
		s.recordTarget(v1Target(p, s.publish[p.ID]))
	}
	return s, nil
}

// V1 bound its UDP socket to the advertised hint port. Never substitute the
// TCP signaling port, guess an address family or pick one of several NICs.
func legacyPublication(p rendezvous.SignalProfile, hint string, adapters []MigrationAdapter) (rendezvous.UDPMappingV2, bool) {
	var result rendezvous.UDPMappingV2
	dst, err := netip.ParseAddrPort(hint)
	filter, e := profileFilter(p)
	if err != nil || e != nil || !filter.AllowsPeerAddress(dst.Addr()) {
		return result, false
	}
	for _, a := range adapters {
		if a.IP.BitLen() != dst.Addr().BitLen() || !filter.Evaluate(a.Candidate).Allow {
			continue
		}
		if result.ID != "" || a.GUID == "" {
			return rendezvous.UDPMappingV2{}, false
		}
		result = rendezvous.UDPMappingV2{ID: "legacy-udp", AdapterGUID: a.GUID, LocalIP: a.IP.String(), LocalPort: dst.Port(), ExternalHost: dst.Addr().String(), ExternalPort: dst.Port()}
	}
	return result, result.ID != ""
}

func endpointMigrationID(i int) string { return "endpoint-" + strconv.Itoa(i+1) }

func v1Target(p rendezvous.SignalProfile, publish []rendezvous.UDPMappingV2) rendezvous.SignalProfileV2 {
	media := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical, InterfaceGlobs: p.AllowedInterfaces, LocalCIDRs: p.AllowedCIDRs, RemoteCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN}
	signal := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
	if p.Mode == rendezvous.ModeVirtualMesh {
		media.Class = rendezvous.EgressMesh
		signal = media
	}
	q := rendezvous.SignalProfileV2{ID: p.ID, Name: p.Name, Mode: p.Mode, URL: p.URL, TLSPolicy: p.TLSPolicy, CertPinSHA256: p.CertPinSHA256,
		TokenRequired: p.TokenRequired, TokenRef: p.TokenRef, ICEServers: slices.Clone(p.ICEServers), SignalEgress: signal, MediaEgress: media, MediaPublish: publish}
	if p.TokenRef != "" {
		q.TokenBindingVer = rendezvous.BindingVersionV1Raw
	}
	for i := range q.ICEServers {
		if q.ICEServers[i].CredentialRef != "" {
			q.ICEServers[i].CredentialBindingVer = rendezvous.BindingVersionV1Raw
		}
	}
	for j, ep := range p.Endpoints {
		dst := rendezvous.EndpointV2{ID: endpointMigrationID(j), Host: ep.Host, Port: uint16(ep.Port), Transport: ep.Transport}
		if ep.Transport == rendezvous.TransportTCPTLS {
			dst.TLSPolicy = rendezvous.TLSSystemCA
		}
		q.Endpoints = append(q.Endpoints, dst)
	}
	return q
}

func TranslateV1ToV2(s EffectiveSignalSnapshot) (rendezvous.LocalProfileV2, []MigrationWarning, error) {
	if s.v1.Version != rendezvous.ProfileVersionV1 {
		return rendezvous.LocalProfileV2{}, nil, errSignalConfig
	}
	cfg := rendezvous.ProfileConfigV2{Version: rendezvous.ProfileVersionV2, DefaultProfileID: s.DefaultProfileID, Profiles: []rendezvous.SignalProfileV2{}, PeerPolicies: s.Policies}
	warnings := slices.Clone(s.warnings)
	for _, p := range s.v1.Profiles {
		q := v1Target(p, s.publish[p.ID])
		if p.AllowProxyTUN {
			// A legacy boolean contains no verified adapter GUID. Narrow the
			// draft and surface the change through the mandatory diff gate.
			q.MediaEgress.AllowProxyTUN, q.SignalEgress.AllowProxyTUN = false, false
			warnings = append(warnings, MigrationWarning{Code: "proxy_adapter_needs_confirmation", ProfileID: p.ID})
		}
		for _, active := range s.Listeners {
			if active.ProfileID == p.ID {
				q.Listeners = append(q.Listeners, active.Listener)
			}
		}
		if p.ListenPort != 0 && (len(q.Listeners) == 0 || int(q.Listeners[0].Port) != p.ListenPort) {
			dormant := legacyListener(p, rendezvous.LegacyWildcardBind, p.ListenPort, false)
			dormant.ID = "dormant"
			q.Listeners = append(q.Listeners, dormant)
			warnings = append(warnings, MigrationWarning{Code: "dormant_listener_preserved_disabled", ProfileID: p.ID, EntryID: dormant.ID})
		}
		cfg.Profiles = append(cfg.Profiles, q)
	}
	for _, active := range s.Listeners {
		if findSignal(s.v1, active.ProfileID).ID != "" {
			continue
		}
		// --direct-listen is legal even when the primary is a server.
		cfg.Profiles = append(cfg.Profiles, cliListenerProfile(active))
	}
	// Round-trip through the strict local codec to detach all slices from
	// the trusted baseline and materialize v1-raw credential metadata.
	data, err := rendezvous.EncodeLocalProfileV2(rendezvous.LocalProfileV2{ProfileConfigV2: cfg})
	if err != nil {
		return rendezvous.LocalProfileV2{}, warnings, err
	}
	local, err := rendezvous.DecodeLocalProfileV2(data)
	return local, warnings, err
}

func ComputeEffectiveV2(cfg rendezvous.ProfileConfigV2, peers []rendezvous.PeerRecord) (EffectiveSignalSnapshot, error) {
	planner, err := rendezvous.NewRoutePlanner(cfg)
	if err != nil {
		return EffectiveSignalSnapshot{}, err
	}
	roles, err := migrationPeers(peers)
	if err != nil {
		return EffectiveSignalSnapshot{}, err
	}
	s := newSignalSnapshot(cfg.DefaultProfileID)
	if len(cfg.Profiles) == 0 {
		return s, nil
	}
	required := map[string]bool{cfg.DefaultProfileID: true}
	for peer := range cfg.PeerPolicies {
		roles[peer] = ""
	}
	for id := range roles {
		p, err := planner.Resolve(id)
		if err != nil {
			return EffectiveSignalSnapshot{}, err
		}
		s.Policies[id] = p
		for _, r := range p.Routes {
			required[r.ProfileID] = true
		}
		for _, a := range p.AcceptEntries {
			required[a.ProfileID] = true
		}
	}
	for _, p := range cfg.Profiles {
		if p.Mode == rendezvous.ModeSignalServer && required[p.ID] {
			s.WSS[p.ID] = p.URL
		}
		for _, l := range p.Listeners {
			if l.Enabled {
				s.Listeners = append(s.Listeners, effectiveListener{ProfileID: p.ID, Listener: l})
			}
		}
		s.recordTarget(p)
	}
	return s, nil
}

// Return every difference for individual review. Empty means that the two
// effective snapshots agree, never that a user authorized a write.
func MigrationDiffGate(before, after EffectiveSignalSnapshot) []MigrationWarning {
	var diff []MigrationWarning
	if before.DefaultProfileID != after.DefaultProfileID {
		diff = append(diff, MigrationWarning{Code: "default_profile_changed", ProfileID: after.DefaultProfileID})
	}
	compareListeners := func(a, b []effectiveListener, code string) {
		for _, entry := range a {
			if !slices.Contains(b, entry) {
				diff = append(diff, MigrationWarning{Code: code, ProfileID: entry.ProfileID, EntryID: entry.Listener.ID})
			}
		}
	}
	compareListeners(after.Listeners, before.Listeners, "listener_added_or_changed")
	compareListeners(before.Listeners, after.Listeners, "listener_removed_or_changed")
	for _, id := range migrationKeys(before.WSS, after.WSS) {
		if before.WSS[id] != after.WSS[id] {
			diff = append(diff, MigrationWarning{Code: "wss_connection_changed", ProfileID: id})
		}
	}
	for _, id := range migrationKeys(before.Policies, after.Policies) {
		a, b := before.Policies[id], after.Policies[id]
		if !reflect.DeepEqual(a.Routes, b.Routes) || a.AllowFallback != b.AllowFallback || a.TotalTimeoutMS != b.TotalTimeoutMS {
			diff = append(diff, MigrationWarning{Code: "outbound_routes_changed", PeerID: id})
		}
		if !reflect.DeepEqual(a.AcceptEntries, b.AcceptEntries) {
			diff = append(diff, MigrationWarning{Code: "inbound_accept_changed", PeerID: id})
		}
	}
	for _, id := range migrationKeys(before.targets, after.targets) {
		if before.targets[id] != after.targets[id] {
			diff = append(diff, MigrationWarning{Code: "destination_or_policy_changed", ProfileID: id})
		}
	}
	if len(diff) > 0 {
		// Bind confirmation to the reviewed target, not just the warning
		// code. Changing a URL or broadening a bind invalidates approval.
		data, _ := json.Marshal([]any{before, before.targets, after, after.targets})
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		for i := range diff {
			diff[i].ReviewDigest = digest
		}
	}
	return diff
}

func migrationKeys[T any](a, b map[string]T) []string {
	all := maps.Clone(a)
	if all == nil {
		all = make(map[string]T)
	}
	maps.Copy(all, b)
	return slices.Sorted(maps.Keys(all))
}

// A V2 runtime override changes only the default target. Explicit policies,
// including routes: [], continue to determine the eligible peer routes.
func overrideSignalV2(cfg rendezvous.ProfileConfigV2, url, pin string, tokenFile bool) (rendezvous.ProfileConfigV2, error) {
	if err := rendezvous.ValidateProfileV2(cfg); err != nil {
		return rendezvous.ProfileConfigV2{}, err
	}
	url, pin = strings.TrimSpace(url), strings.TrimSpace(pin)
	if len(cfg.Profiles) == 0 || url == "" && pin == "" && !tokenFile {
		return cfg, nil
	}
	cfg.Profiles = slices.Clone(cfg.Profiles)
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		if p.ID != cfg.DefaultProfileID {
			continue
		}
		if p.Mode != rendezvous.ModeSignalServer {
			if url == "" {
				return rendezvous.ProfileConfigV2{}, errSignalDraft
			}
			// Do not change an explicit direct binding into a WSS route.
			id := "cli-server"
			for j := 1; slices.ContainsFunc(cfg.Profiles, func(q rendezvous.SignalProfileV2) bool { return q.ID == id }); j++ {
				id = fmt.Sprintf("cli-server-%d", j)
			}
			cfg.DefaultProfileID = id
			cfg.Profiles = append(cfg.Profiles, rendezvous.SignalProfileV2{ID: id, Name: "CLI override", Mode: rendezvous.ModeSignalServer,
				SignalEgress: p.SignalEgress, MediaEgress: p.MediaEgress, ICETransportPolicy: p.ICETransportPolicy, ICEServers: p.ICEServers})
			p = &cfg.Profiles[len(cfg.Profiles)-1]
		}
		if url != "" && url != p.URL {
			p.URL, p.TLSPolicy, p.CertPinSHA256 = url, rendezvous.TLSSystemCA, ""
			p.TokenRef, p.TokenBindingVer, p.TokenRequired = "", "", false
		}
		if pin != "" && pin != p.CertPinSHA256 {
			p.TLSPolicy, p.CertPinSHA256 = rendezvous.TLSPinnedCert, pin
			p.TokenRef, p.TokenBindingVer = "", ""
		}
		if tokenFile {
			p.TokenRef, p.TokenBindingVer, p.TokenRequired = "", "", true
		}
		break
	}
	if err := rendezvous.ValidateProfileV2(cfg); err != nil {
		return rendezvous.ProfileConfigV2{}, err
	}
	return cfg, nil
}
