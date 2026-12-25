//go:build windows

package wintransfer

import (
	"errors"
	"testing"

	"landremote/internal/input"
	"landremote/internal/transfer"
)

func TestDropUserMustMatchActiveConsole(t *testing.T) {
	user := dropUser{3, "alice"}
	for _, tc := range []struct {
		user, owner dropUser
		console     uint32
		want        bool
	}{
		{user, user, 3, true},
		{user, user, 4, false},
		{user, dropUser{3, "bob"}, 3, false},
		{user, dropUser{4, "alice"}, 3, false},
		{user, dropUser{}, 3, false},
		{dropUser{3, ""}, dropUser{3, ""}, 3, false},
		{dropUser{0, "alice"}, dropUser{0, "alice"}, 0, false},
		{dropUser{^uint32(0), "alice"}, dropUser{^uint32(0), "alice"}, ^uint32(0), false},
	} {
		if tc.user.matches(tc.owner, tc.console) != tc.want {
			t.Errorf("unexpected session decision: %+v", tc)
		}
	}
}

func TestSessionSwitchDiscardsEveryRoute(t *testing.T) {
	first := dropSession{dropUser{3, "alice"}, 42}
	for _, candidate := range []dropCandidate{{}, {kind: "desktop", dir: t.TempDir()}, {window: 1, pid: 8}} {
		for _, last := range []dropSession{
			first, {}, {dropUser{4, "alice"}, 42}, {dropUser{3, "bob"}, 42}, {first.dropUser, 43},
		} {
			calls := 0
			current := func() (dropSession, error) {
				calls++
				if calls == 1 {
					return first, nil
				}
				if last == (dropSession{}) {
					return last, ErrDropSessionMismatch
				}
				return last, nil
			}
			got, err := inDropSession(current, func(s dropSession) (ResolvedDropTarget, error) {
				if s != first {
					t.Fatal("inspected wrong session")
				}
				return candidate.route(true, true, func() (string, error) { return t.TempDir(), nil })
			})
			if calls != 2 {
				t.Fatal("session not rechecked")
			}
			if last == first {
				if err != nil || got.Route == "" {
					t.Fatal("denied stable session", got, err)
				}
			} else if !errors.Is(err, ErrDropSessionMismatch) || got != (ResolvedDropTarget{}) {
				t.Errorf("retained destination across session change: %+v, %v", got, err)
			}
		}
	}
	if _, err := inDropSession(func() (dropSession, error) {
		return dropSession{}, ErrDropSessionMismatch
	}, nil); !errors.Is(err, ErrDropSessionMismatch) {
		t.Fatal("attempted inspection before authentication", err)
	}
	if got, err := inDropSession(func() (dropSession, error) { return first, nil },
		func(dropSession) (ResolvedDropTarget, error) {
			return ResolvedDropTarget{Dir: "foreign"}, ErrDropSessionMismatch
		}); !errors.Is(err, ErrDropSessionMismatch) || got != (ResolvedDropTarget{}) {
		t.Fatal("inspection error must not trigger fallback", got, err)
	}
}

func TestOLEInspectionUsesNearestRegistration(t *testing.T) {
	// A synthetic child -> view -> root hierarchy. No HWNDs or messages.
	for _, tc := range []struct {
		registered, foreign, want uintptr
		wantErr                   error
	}{
		{0, 0, 0, nil}, {1, 0, 1, nil}, {2, 0, 2, nil}, {3, 0, 3, nil},
		{4, 0, 0, nil}, {2, 2, 0, ErrDropSessionMismatch}, {3, 2, 0, ErrDropSessionMismatch},
	} {
		got, err := findOLEWindow(1, 3, func(h uintptr) (uint32, error) {
			if h == tc.foreign {
				return 0, ErrDropSessionMismatch
			}
			return uint32(h) + 10, nil
		}, func(h uintptr) bool {
			if h == tc.foreign || h > 3 {
				t.Fatal("probed outside verified hierarchy")
			}
			return tc.registered != 0 && h >= tc.registered
		}, func(h uintptr) uintptr { return h + 1 })
		if !errors.Is(err, tc.wantErr) || got.window != tc.want || (tc.want != 0 && got.pid != uint32(tc.want)+10) {
			t.Errorf("%+v: %+v, %v", tc, got, err)
		}
	}
	if oleDropHint(0) {
		t.Fatal("null window advertised an OLE registration")
	}
}

func TestUnavailableUserCannotResolveDrop(t *testing.T) {
	for _, u := range []*UserContext{nil, {}, {initialized: true, closed: true}} {
		g := DropGeometryState{GeometryRevision: 1, Video: input.Rect{Width: 1, Height: 1}, Monitor: input.Rect{Width: 1, Height: 1}}
		if got, err := u.ResolveDropRequest(g, DropCoordinateRequest{GeometryRevision: 1}, true, true); err == nil || got != (ResolvedDropTarget{}) {
			t.Fatal("resolved request without a user", got, err)
		}
		if got := u.ResolveDropTarget(0, 0); got.Err == nil || got.Dir != "" {
			t.Fatal("legacy drop bypassed user check", got)
		}
		for _, point := range []bool{false, true} {
			if dir, err := (Store{User: u}).Resolve(transfer.Offer{TargetKind: transfer.Drop, HasDropPoint: point}); err == nil || dir != "" {
				t.Fatal("store bypassed user check", dir, err)
			}
		}
	}
}
