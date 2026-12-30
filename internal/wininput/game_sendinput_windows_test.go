package wininput

import (
	"slices"
	"testing"
	"unsafe"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

type simulatedDesktop struct {
	live, grant            hostaccess.Desktop
	changedOwner, inactive bool
	batches                [][]nativeInput
	submit                 func(int) int
}

func (s *simulatedDesktop) device() *SendInputDevice {
	s.live, s.grant = hostaccess.UserDesktop, hostaccess.UserDesktop
	return desktopSendInput(func() hostaccess.Desktop { return s.live },
		func() hostaccess.Desktop { return s.grant }, nil,
		desktopSendInputOps{
			currentThreadDesktop: func() uintptr { return 1 },
			inputDesktopActive:   func(desk uintptr) bool { return desk == 1 && !s.inactive },
			gameOwner:            func() bool { return !s.changedOwner },
			submit: func(in []nativeInput) uintptr {
				s.batches = append(s.batches, slices.Clone(in))
				if s.submit != nil {
					return uintptr(s.submit(len(in)))
				}
				return uintptr(len(in))
			},
		})
}

func gameClaim() bool { return true }

func TestGameBatchOrderingAndValidation(t *testing.T) {
	var s simulatedDesktop
	d := s.device()
	moveEvent := input.Event{Kind: input.Relative, X: -131068, Y: 27}
	down := input.Event{Kind: input.Button, Code: 4, Down: true}
	ctrl := input.Event{Kind: input.Key, Code: 0xe4, Down: true}
	for _, pair := range [][2]input.Event{
		{moveEvent, down},
		{{}, ctrl},
		{moveEvent, {Kind: input.Wheel, X: -1200, Y: 1}},
		{{}, {}},
	} {
		if err := d.ApplyGameBatch(pair[0], pair[1], gameClaim); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.batches) != 3 {
		t.Fatalf("got %d calls", len(s.batches))
	}
	movement := nativeInput{Union: mouseInput{Flags: 1, X: -131068, Y: 27}}
	if !slices.Equal(s.batches[0], []nativeInput{movement, {Union: mouseInput{Flags: 0x80, Data: 1}}}) ||
		!slices.Equal(s.batches[2], []nativeInput{movement, {Union: mouseInput{Flags: 0x800, Data: 1}}, {Union: mouseInput{Flags: 0x1000, Data: 0xfffffb50}}}) {
		t.Fatal("bad relative, button or wheel flags, data or order")
	}
	k := *(*keyboardInput)(unsafe.Pointer(&s.batches[1][0].Union))
	if len(s.batches[1]) != 1 || s.batches[1][0].Type != keyboard || k != (keyboardInput{Scan: 0x1d, Flags: 9}) {
		t.Fatal("bad extended key or stale record")
	}
	for _, pair := range [][2]input.Event{
		{{Kind: input.Absolute}, {}},
		{{Kind: input.Relative, X: 131069}, {}},
		{{Kind: input.Relative, Down: true}, {}},
		{{Kind: input.Relative, Code: 3}, {}},
		{moveEvent, down}, {moveEvent, ctrl},
		{moveEvent, {Kind: input.Button, Code: 6}},
		{moveEvent, {Kind: input.Button, Code: 2}},
		{moveEvent, {Kind: input.Key, Code: 0xe8, Down: true}},
		{moveEvent, {Kind: input.Wheel, X: -1201}},
	} {
		if err := d.ApplyGameBatch(pair[0], pair[1], gameClaim); err != input.ErrEvent {
			t.Fatalf("accepted malformed input %+v", pair)
		}
	}
	if d.Apply(input.Event{Kind: input.Absolute}) != input.ErrDevice || len(s.batches) != 3 {
		t.Fatal("legacy path reached held game controls")
	}
	d.ReleaseAll()
	d.ReleaseAll()
	if len(s.batches) != 4 || !slices.Equal(s.batches[3], nativeRecords([]Action{{Flags: 0x100, Data: 1}, {Type: keyboard, Scan: 0x1d, Flags: 11}})) {
		t.Fatal("game release lost, reordered or duplicated")
	}
}

func TestGameBatchRequiresFinalClaimOnAuthorizedOrdinaryDesktop(t *testing.T) {
	moveEvent := input.Event{Kind: input.Relative, X: 1}
	for _, tc := range []string{"revoked", "winlogon", "unknown", "inactive", "owner", "claim", "ordinary", "unbound"} {
		t.Run(tc, func(t *testing.T) {
			var s simulatedDesktop
			d := s.device()
			switch tc {
			case "revoked":
				s.grant = hostaccess.Unknown
			case "winlogon":
				s.grant, s.live = hostaccess.LoginScreen, hostaccess.LoginScreen
			case "unknown":
				s.live = hostaccess.Unknown
			case "inactive":
				s.inactive = true
			case "owner":
				s.changedOwner = true
			case "ordinary":
				d = ordinarySendInput(func() bool { return true }, nil, nil)
			case "unbound":
				d = NewAuthorizedDesktopSendInput(nil)
			}
			var claims int
			err := d.ApplyGameBatch(moveEvent, input.Event{Kind: input.Button, Code: 1, Down: true}, func() bool {
				claims++
				return false
			})
			d.ReleaseAll()
			if err != input.ErrDevice || len(s.batches) != 0 || (claims == 1) != (tc == "claim") {
				t.Fatalf("err=%v claims=%d submissions=%d", err, claims, len(s.batches))
			}
		})
	}
}

func TestGameBatchShortWritesNeverRepeatMovementOrDown(t *testing.T) {
	for want := 1; want <= 3; want++ {
		for sent := range want {
			var s simulatedDesktop
			d := s.device()
			if err := d.ApplyGameBatch(input.Event{}, input.Event{Kind: input.Key, Code: 4, Down: true}, gameClaim); err != nil {
				t.Fatal(err)
			}
			var motion input.Event
			edge := input.Event{Kind: input.Button, Code: 1, Down: true}
			if want > 1 {
				motion = input.Event{Kind: input.Relative, X: 1}
			}
			if want == 3 {
				edge = input.Event{Kind: input.Wheel, X: -1, Y: 2}
			}
			s.submit = func(n int) int {
				if n != want {
					t.Fatalf("request count=%d want=%d", n, want)
				}
				return sent
			}
			if err := d.ApplyGameBatch(motion, edge, gameClaim); err != input.ErrDevice {
				t.Fatalf("accepted %d/%d", sent, want)
			}
			s.submit = nil
			d.ReleaseAll()
			ups := []Action{{Type: keyboard, Flags: 10, Scan: 0x1e}}
			if want != 3 {
				ups = append([]Action{{Flags: 4}}, ups...)
			}
			if len(s.batches) != 3 || !slices.Equal(s.batches[2], nativeRecords(ups)) {
				t.Fatalf("bad cleanup for %d/%d", sent, want)
			}
		}
	}
}

func TestGamePanicRetainsPossibleDownForBoundedCleanup(t *testing.T) {
	var s simulatedDesktop
	d := s.device()
	for i := uint16(1); i < 5; i++ {
		if err := d.ApplyGameBatch(input.Event{}, input.Event{Kind: input.Button, Code: i, Down: true}, gameClaim); err != nil {
			t.Fatal(err)
		}
	}
	s.submit = func(int) int { panic("unknown native result") }
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected submission panic")
			}
		}()
		d.ApplyGameBatch(input.Event{}, input.Event{Kind: input.Button, Code: 5, Down: true}, gameClaim)
	}()
	s.submit = nil
	d.ReleaseAll()
	if len(s.batches) != 7 || len(s.batches[5]) != 3 || len(s.batches[6]) != 2 {
		t.Fatal("unbounded cleanup or missing uncertain Down")
	}
	for i, record := range slices.Concat(s.batches[5], s.batches[6]) {
		if record != nativeRecords([]Action{buttonAction(uint16(i+1), false)})[0] {
			t.Fatal("unexpected cleanup action")
		}
	}
}

func TestGameCleanupCannotLeakIntoAnotherGrant(t *testing.T) {
	for _, change := range []string{"owner", "revocation", "desktop", "partial"} {
		t.Run(change, func(t *testing.T) {
			var s simulatedDesktop
			d := s.device()
			s.submit = func(n int) int {
				switch change {
				case "owner":
					s.changedOwner = true
				case "revocation":
					s.grant = hostaccess.Unknown
				case "desktop":
					s.inactive = true
				case "partial":
					return 0
				}
				return n
			}
			down := input.Event{Kind: input.Button, Code: 2, Down: true}
			if err := d.ApplyGameBatch(input.Event{}, down, gameClaim); err != input.ErrDevice {
				t.Fatal("lost postcondition reported as success")
			}
			d.ReleaseAll()
			s.changedOwner, s.inactive, s.grant, s.submit = false, false, hostaccess.UserDesktop, nil
			d.ReleaseAll()
			want := 1
			if change == "partial" {
				want++
			}
			if d.GameInputHealthy() || d.Apply(input.Event{Kind: input.Absolute}) != input.ErrDevice ||
				d.ApplyGameBatch(input.Event{}, down, gameClaim) != input.ErrDevice || len(s.batches) != want || len(d.pendingRelease) != 0 {
				t.Fatal("uncertain release retried or device rearmed")
			}
		})
	}
}
