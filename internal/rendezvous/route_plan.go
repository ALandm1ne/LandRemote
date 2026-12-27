package rendezvous

import (
	"errors"
	"slices"
)

// routeProfile is built once per profile. A policy with an empty endpoint
// selection can validate an entire tunnel in constant time.
type routeProfile struct {
	profile   SignalProfileV2
	endpoints map[string]EndpointV2
	listeners map[string]ListenerV2
	allTLS    bool
}

func indexRouteProfile(p SignalProfileV2) (routeProfile, error) {
	index := routeProfile{profile: p, endpoints: make(map[string]EndpointV2), listeners: make(map[string]ListenerV2), allTLS: true}
	for _, ep := range p.Endpoints {
		if err := ep.validate(); err != nil {
			return routeProfile{}, err
		}
		if _, ok := index.endpoints[ep.ID]; ok {
			return routeProfile{}, errors.New("profiles: duplicate endpoint ID")
		}
		index.endpoints[ep.ID] = ep
		index.allTLS = index.allTLS && ep.Transport == TransportTCPTLS
	}
	for _, l := range p.Listeners {
		if err := l.validate(); err != nil {
			return routeProfile{}, err
		}
		if _, ok := index.listeners[l.ID]; ok {
			return routeProfile{}, errors.New("profiles: duplicate listener ID")
		}
		index.listeners[l.ID] = l
	}
	return index, nil
}

func (p routeProfile) validateRoute(r RouteSpecV2) error {
	invalid := errors.New("profiles: route conflicts with profile or egress")
	if r.DialTimeoutMS != 0 && (r.DialTimeoutMS < 250 || r.DialTimeoutMS > 10000) {
		return errors.New("profiles: dial timeout out of range")
	}
	switch r.Kind {
	case PathSignalServer:
		if p.profile.Mode != ModeSignalServer || len(r.EndpointIDs) != 0 {
			return invalid
		}
		return nil
	case PathDirectLAN:
		if p.profile.Mode != ModeDirectEndpoint || p.profile.SignalEgress.Class != EgressPhysical {
			return invalid
		}
	case PathVirtualMesh:
		if p.profile.Mode != ModeVirtualMesh || p.profile.SignalEgress.Class != EgressMesh {
			return invalid
		}
	case PathTunnelEndpoint:
		if p.profile.Mode != ModeDirectEndpoint || len(r.EndpointIDs) == 0 && !p.allTLS {
			return invalid
		}
	default:
		return errors.New("profiles: unknown route kind")
	}
	if len(p.endpoints) == 0 {
		return errors.New("profiles: listener-only profile cannot dial")
	}
	seen := make(map[string]bool)
	for _, id := range r.EndpointIDs {
		ep, ok := p.endpoints[id]
		if !ok || seen[id] {
			return errors.New("profiles: unknown or duplicate route endpoint")
		}
		if r.Kind == PathTunnelEndpoint && ep.Transport != TransportTCPTLS {
			return invalid
		}
		seen[id] = true
	}
	return nil
}

func (policy PeerPolicyV2) validate(profiles map[string]routeProfile) error {
	if policy.Routes == nil {
		return errors.New("profiles: missing routes")
	}
	if policy.TotalTimeoutMS != 0 && (policy.TotalTimeoutMS < 1000 || policy.TotalTimeoutMS > 30000) {
		return errors.New("profiles: total timeout out of range")
	}
	for _, r := range policy.Routes {
		p, ok := profiles[r.ProfileID]
		if !ok {
			return errors.New("profiles: unknown route profile")
		}
		if err := p.validateRoute(r); err != nil {
			return err
		}
	}
	type entryKey struct{ profile, listener string }
	seen := make(map[entryKey]bool)
	for _, entry := range policy.AcceptEntries {
		p, ok := profiles[entry.ProfileID]
		if !ok {
			return errors.New("profiles: unknown inbound profile")
		}
		if p.profile.Mode == ModeSignalServer {
			key := entryKey{entry.ProfileID, ""}
			if len(entry.ListenerIDs) != 0 || seen[key] {
				return errors.New("profiles: invalid inbound server entry")
			}
			seen[key] = true
			continue
		}
		if len(entry.ListenerIDs) == 0 {
			return errors.New("profiles: missing inbound listener IDs")
		}
		for _, id := range entry.ListenerIDs {
			key := entryKey{entry.ProfileID, id}
			if _, ok := p.listeners[id]; !ok || seen[key] {
				return errors.New("profiles: unknown or duplicate inbound listener")
			}
			seen[key] = true
		}
	}
	return nil
}

// The default supplies a single route only for peers without a policy.
// No implicit fallback or inbound permission is synthesized.
func defaultRoute(p SignalProfileV2) (RouteSpecV2, bool) {
	route := RouteSpecV2{ProfileID: p.ID}
	switch {
	case p.Mode == ModeSignalServer:
		route.Kind = PathSignalServer
	case len(p.Endpoints) == 0:
		return RouteSpecV2{}, false
	case p.Mode == ModeVirtualMesh:
		route.Kind = PathVirtualMesh
	case p.SignalEgress.Class == EgressCustomVirtual:
		route.Kind = PathTunnelEndpoint
	default:
		route.Kind = PathDirectLAN
	}
	return route, true
}

func clonePolicy(p PeerPolicyV2) PeerPolicyV2 {
	p.Routes = slices.Clone(p.Routes)
	for i := range p.Routes {
		p.Routes[i].EndpointIDs = slices.Clone(p.Routes[i].EndpointIDs)
	}
	p.AcceptEntries = slices.Clone(p.AcceptEntries)
	for i := range p.AcceptEntries {
		p.AcceptEntries[i].ListenerIDs = slices.Clone(p.AcceptEntries[i].ListenerIDs)
	}
	return p
}

// RoutePlanner holds an immutable index of an already validated snapshot.
// It retains no caller-owned slices, local credentials or runtime history.
type RoutePlanner struct {
	defaults  PeerPolicyV2
	policies  map[string]PeerPolicyV2
	endpoints map[string][]string
	enabled   map[string]map[string]bool
}

func NewRoutePlanner(cfg ProfileConfigV2) (*RoutePlanner, error) {
	if err := ValidateProfileV2(cfg); err != nil {
		return nil, err
	}
	plan := &RoutePlanner{
		defaults:  PeerPolicyV2{Routes: []RouteSpecV2{}},
		policies:  make(map[string]PeerPolicyV2),
		endpoints: make(map[string][]string),
		enabled:   make(map[string]map[string]bool),
	}
	for _, p := range cfg.Profiles {
		if p.ID == cfg.DefaultProfileID {
			if r, ok := defaultRoute(p); ok {
				plan.defaults.Routes = []RouteSpecV2{r}
			}
		}
		for _, ep := range p.Endpoints {
			plan.endpoints[p.ID] = append(plan.endpoints[p.ID], ep.ID)
		}
		if p.Mode != ModeSignalServer {
			plan.enabled[p.ID] = make(map[string]bool)
			for _, l := range p.Listeners {
				plan.enabled[p.ID][l.ID] = l.Enabled
			}
		}
	}
	for peer, p := range cfg.PeerPolicies {
		plan.policies[peer] = clonePolicy(p)
	}
	return plan, nil
}

func ResolveRoutePlan(cfg ProfileConfigV2, peer string) (PeerPolicyV2, error) {
	planner, err := NewRoutePlanner(cfg)
	if err != nil {
		return PeerPolicyV2{}, err
	}
	return planner.Resolve(peer)
}

// Resolve returns independent slices in configured order. A zero WSS dial
// timeout means the remainder of the total preparation budget. The caller
// must still honor the session commit gate before attempting any fallback.
func (plan *RoutePlanner) Resolve(peer string) (PeerPolicyV2, error) {
	if !fullDeviceID.MatchString(peer) {
		return PeerPolicyV2{}, ErrPeerUnknown
	}
	policy, ok := plan.policies[peer]
	if !ok {
		policy = plan.defaults
	}
	if !policy.AllowFallback && len(policy.Routes) > 1 {
		policy.Routes = policy.Routes[:1]
	}
	policy = clonePolicy(policy)
	if policy.TotalTimeoutMS == 0 {
		policy.TotalTimeoutMS = 6000
	}
	for i := range policy.Routes {
		r := &policy.Routes[i]
		if len(r.EndpointIDs) == 0 {
			r.EndpointIDs = slices.Clone(plan.endpoints[r.ProfileID])
		}
		if r.DialTimeoutMS == 0 {
			switch r.Kind {
			case PathDirectLAN:
				r.DialTimeoutMS = 800
			case PathVirtualMesh:
				r.DialTimeoutMS = 1500
			case PathTunnelEndpoint:
				r.DialTimeoutMS = 2000
			}
		}
	}
	active := policy.AcceptEntries[:0]
	for _, entry := range policy.AcceptEntries {
		if enabled, direct := plan.enabled[entry.ProfileID]; direct {
			entry.ListenerIDs = slices.DeleteFunc(entry.ListenerIDs, func(id string) bool { return !enabled[id] })
			if len(entry.ListenerIDs) == 0 {
				continue
			}
		}
		active = append(active, entry)
	}
	policy.AcceptEntries = active
	return policy, nil
}
