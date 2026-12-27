package hostaccess

import (
	"fmt"
	"testing"
)

func fixture() (State, Evidence) {
	b := Binding{Peer: "device-A", Viewer: "connection-A", Session: "session-A"}
	return State{Grant: Grant{Binding: b, Paired: true, UnattendedLogin: true, OrdinaryInput: true}, Desktop: LoginScreen, Revision: 1}, Evidence{Binding: b, Revision: 1}
}

// Rows are the only possible positive decisions. Walk the full product,
// including unrecognized enums, so adding an implicit fallback breaks a test.
func TestPermissionMatrix(t *testing.T) {
	const login, ordinary, paired = 1, 2, 4
	for bits := 0; bits < 8; bits++ {
		for _, d := range []Desktop{Unknown, LoginScreen, UserDesktop, 255} {
			for _, a := range []Action{0, RequestLoginInput, RequestOrdinaryInput, 255} {
				s, e := fixture()
				s.Grant.Paired = bits&paired != 0
				s.Grant.UnattendedLogin = bits&login != 0
				s.Grant.OrdinaryInput = bits&ordinary != 0
				s.Desktop = d
				var want bool
				switch bits {
				case paired | ordinary:
					want = d == UserDesktop && a == RequestOrdinaryInput
				case paired | login | ordinary:
					want = (d == LoginScreen && a == RequestLoginInput) || (d == UserDesktop && a == RequestOrdinaryInput)
				}
				if got := s.Allows(e, a); got != want {
					t.Errorf("bits=%03b desktop=%d action=%d: got %t, want %t", bits, d, a, got, want)
				}
			}
		}
	}
}

func TestBindingAndFreshness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*State, *Evidence)
	}{
		{"zero state", func(s *State, _ *Evidence) { *s = State{} }},
		{"zero evidence", func(_ *State, e *Evidence) { *e = Evidence{} }},
		{"other peer same channel and session", func(_ *State, e *Evidence) { e.Binding.Peer = "device-B" }},
		{"peer differs only by case", func(_ *State, e *Evidence) { e.Binding.Peer = "device-a" }},
		{"same peer reconnected", func(_ *State, e *Evidence) { e.Binding.Viewer = "connection-B" }},
		{"other host session", func(_ *State, e *Evidence) { e.Binding.Session = "session-B" }},
		{"missing peer on both sides", func(s *State, e *Evidence) { s.Grant.Binding.Peer, e.Binding.Peer = "", "" }},
		{"missing viewer on both sides", func(s *State, e *Evidence) { s.Grant.Binding.Viewer, e.Binding.Viewer = "", "" }},
		{"missing session on both sides", func(s *State, e *Evidence) { s.Grant.Binding.Session, e.Binding.Session = "", "" }},
		{"unknown revision on both sides", func(s *State, e *Evidence) { s.Revision, e.Revision = 0, 0 }},
		{"previous revision", func(s *State, _ *Evidence) { s.Revision++ }},
		{"future revision", func(_ *State, e *Evidence) { e.Revision++ }},
		{"denial ahead of grant", func(s *State, e *Evidence) {
			s.LocalDenyFloor, s.GrantDenyFloor, e.GrantDenyFloor = 9, 8, 8
		}},
		{"evidence before denial", func(s *State, e *Evidence) {
			s.LocalDenyFloor, s.GrantDenyFloor, e.GrantDenyFloor = 9, 9, 8
		}},
	} {
		for _, da := range []struct {
			d Desktop
			a Action
		}{{LoginScreen, RequestLoginInput}, {UserDesktop, RequestOrdinaryInput}} {
			t.Run(fmt.Sprintf("%s/action%d", tc.name, da.a), func(t *testing.T) {
				s, e := fixture()
				s.Desktop = da.d
				if !s.Allows(e, da.a) {
					t.Fatal("invalid positive control")
				}
				tc.change(&s, &e)
				if s.Allows(e, da.a) {
					t.Fatal("accepted invalid binding or evidence")
				}
			})
		}
	}
}

func TestManualLoginAndRelock(t *testing.T) {
	s, locked := fixture()
	for i, step := range []struct {
		name            string
		desktop         Desktop
		login, ordinary bool
	}{
		{"locked", LoginScreen, true, false},
		{"human signing in; state unresolved", Unknown, false, false},
		{"same viewer after manual login", UserDesktop, false, true},
		{"relocked", LoginScreen, true, false},
	} {
		s.Desktop, s.Revision = step.desktop, uint64(i+1) // grant unchanged throughout
		e := Evidence{Binding: locked.Binding, Revision: s.Revision}
		if s.Allows(e, RequestLoginInput) != step.login || s.Allows(e, RequestOrdinaryInput) != step.ordinary {
			t.Fatalf("%s: wrong permissions", step.name)
		}
		if i > 0 && (s.Allows(locked, RequestLoginInput) || s.Allows(locked, RequestOrdinaryInput)) {
			t.Fatalf("%s: reused original evidence", step.name)
		}
	}
}

func TestRevokeAndRegrant(t *testing.T) {
	for _, a := range []Action{RequestLoginInput, RequestOrdinaryInput} {
		s, old := fixture()
		permission := &s.Grant.UnattendedLogin
		if a == RequestOrdinaryInput {
			s.Desktop, permission = UserDesktop, &s.Grant.OrdinaryInput
		}
		if !s.Allows(old, a) {
			t.Fatal("expected initial authorization")
		}
		*permission = false
		s.Revision++
		fresh := Evidence{Binding: old.Binding, Revision: s.Revision}
		if s.Allows(old, a) || s.Allows(fresh, a) {
			t.Fatalf("action %d survived revocation", a)
		}
		*permission = true
		s.Revision++
		if s.Allows(old, a) || s.Allows(fresh, a) {
			t.Fatalf("action %d: regrant revived stale evidence", a)
		}
		fresh.Revision = s.Revision
		if !s.Allows(fresh, a) {
			t.Fatalf("action %d: fresh authorized binding denied", a)
		}
	}
}

// A login opt-in can never stand in for revoked control or pairing. Exercise
// the same evidence history across desktops, including a round trip to the
// original grant, so an old receipt cannot regain authority.
func TestHostAccessControlLifecycle(t *testing.T) {
	s, e := fixture()
	var history []Evidence
	for i, step := range []struct {
		name                   string
		desktop                Desktop
		paired, control, login bool
		want                   Action
	}{
		{"full control", UserDesktop, true, true, true, RequestOrdinaryInput},
		{"secure desktop", LoginScreen, true, true, true, RequestLoginInput},
		{"revoked while locked", LoginScreen, true, false, true, 0},
		{"view only after unlock", UserDesktop, true, false, true, 0},
		{"ordinary only", UserDesktop, true, true, false, RequestOrdinaryInput},
		{"login denied", LoginScreen, true, true, false, 0},
		{"console switching", Unknown, true, true, true, 0},
		{"pair removed", LoginScreen, false, true, true, 0},
		{"still unpaired", UserDesktop, false, true, true, 0},
		{"new control grant", UserDesktop, true, true, true, RequestOrdinaryInput},
	} {
		s.Desktop, s.Revision = step.desktop, uint64(i+1)
		s.Grant.Paired, s.Grant.OrdinaryInput, s.Grant.UnattendedLogin = step.paired, step.control, step.login
		e.Revision = s.Revision
		for _, a := range []Action{RequestLoginInput, RequestOrdinaryInput} {
			if s.Allows(e, a) != (a == step.want) {
				t.Fatalf("%s: wrong decision for action %d", step.name, a)
			}
			for _, old := range history {
				if s.Allows(old, a) {
					t.Fatalf("%s: accepted revision %d for action %d", step.name, old.Revision, a)
				}
			}
		}
		history = append(history, e)
	}
}
