// Package hostaccess evaluates host-side authorization. It authenticates nobody
// and has no access to the host, network, credentials, or grant store.
package hostaccess

// Binding scopes a decision to one authenticated device, one live viewer
// connection, and one host logon-session instance. IDs are opaque and exact.
// A reconnect, reboot, or session switch must not recycle a binding.
type Binding struct {
	Peer, Viewer, Session string
}

// Grant is the host owner's current policy resolved for this binding. OrdinaryInput
// reflects enabled remote control. UnattendedLogin can further restrict Winlogon and SAS.
type Grant struct {
	Binding         Binding
	Paired          bool
	UnattendedLogin bool
	OrdinaryInput   bool
}

type Desktop uint8

const (
	Unknown     Desktop = iota // includes transitions, conflicts and unsupported desktops
	LoginScreen                // active console Winlogon desktop (lock, sign-in or UAC)
	UserDesktop                // positively identified ordinary logged-in desktop
)

type Action uint8

const (
	RequestLoginInput Action = iota + 1
	RequestOrdinaryInput
)

// State is one coherent, current, trusted host snapshot. Revision must be
// nonzero and never reused for this binding, even across revoke/regrant or a
// round trip to the same desktop. See README.md for the authority contract.
type State struct {
	Grant    Grant
	Desktop  Desktop
	Revision uint64

	// GrantDenyFloor is the last denial incorporated into this grant.
	// LocalDenyFloor can advance before a replacement policy is durable.
	// Standalone uses only Revision and leaves both floors at zero.
	GrantDenyFloor uint64
	LocalDenyFloor uint64
}

// Evidence is supplied by the trusted channel/session verifier, NOT decoded
// from a viewer assertion. Revision identifies the snapshot it verified.
type Evidence struct {
	Binding        Binding
	Revision       uint64
	GrantDenyFloor uint64
}

// Allows answers only for this action at this snapshot; true is not a lease.
func (s State) Allows(e Evidence, action Action) bool {
	b := s.Grant.Binding
	if !s.Grant.OrdinaryInput || !s.Grant.Paired || b.Peer == "" || b.Viewer == "" || b.Session == "" || b != e.Binding {
		return false
	}
	if s.Revision == 0 || s.Revision != e.Revision ||
		s.GrantDenyFloor < s.LocalDenyFloor || e.GrantDenyFloor != s.GrantDenyFloor {
		return false
	}
	switch action {
	case RequestLoginInput:
		return s.Desktop == LoginScreen && s.Grant.UnattendedLogin
	case RequestOrdinaryInput:
		return s.Desktop == UserDesktop
	default:
		return false
	}
}
