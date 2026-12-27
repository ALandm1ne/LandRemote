package inputwire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

type wireCase struct {
	Name, Dir, Hex, Text string
}

type goldenCases struct {
	Kind, Version                byte
	UnicodeVersion, RangesSHA256 string
	Valid, Invalid               []wireCase
}

func loadCases(t *testing.T, name string) goldenCases {
	t.Helper()
	data, err := os.ReadFile("../../testdata/" + name + "-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases goldenCases
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Valid) == 0 || len(cases.Invalid) == 0 {
		t.Fatal("empty fixtures")
	}
	return cases
}

func (tc wireCase) bytes(t *testing.T) []byte {
	t.Helper()
	b, err := hex.DecodeString(tc.Hex)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (tc wireCase) dir(t *testing.T) Direction {
	t.Helper()
	switch tc.Dir {
	case "H>C":
		return HostToController
	case "C>H":
		return ControllerToHost
	default:
		t.Fatal(tc.Dir)
		return 0
	}
}

func TestMobileGuardGolden(t *testing.T) {
	cases := loadCases(t, "mobile-guard")
	f := FrameRef{0x2122232425262728, 0x3132333435363738, 0x4142434445464748}
	r := [16]byte{0x90, 0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f}
	const serial = 0xa1a2a3a4a5a6a7a8
	want := []MobileGuard{
		{Op: OpForegroundChallenge, FrameRef: f},
		{Op: OpForegroundReply, FrameRef: f, PresentID: 0x5152535455565758, VisibilityEpoch: 0x6162636465666768, WindowGeneration: 0x7172737475767778, FocusGeneration: 0x8182838485868788},
		{Op: OpBindTarget, FrameRef: f},
		{Op: OpTargetBound, TargetRef: r, RemainingMS: 0x123},
		{Op: OpPrepareText, TargetRef: r, Serial: serial, FrameRef: f, ByteCount: 6, UnitCount: 2},
		{Op: OpTextReady, Serial: serial, RemainingMS: 0x123},
		{Op: OpTextResult, Serial: serial},
		{Op: OpCancelTarget, TargetRef: r},
	}
	if cases.Kind != MsgMobileGuard || cases.Version != 1 || len(cases.Valid) != len(want) {
		t.Fatal("guard protocol drift")
	}
	for i, tc := range cases.Valid {
		t.Run(tc.Name, func(t *testing.T) {
			m := want[i]
			m.InputEpoch, m.RequestSeq = 0x0102030405060708, 0x1112131415161718
			b, dir := tc.bytes(t), tc.dir(t)
			if len(b) != []int{44, 76, 44, 39, 72, 31, 29, 36}[i] {
				t.Fatal(len(b))
			}
			got, err := DecodeMobileGuard(false, b, dir)
			if err != nil || got != m {
				t.Fatalf("%+v %v", got, err)
			}
			if enc, err := EncodeMobileGuard(m, dir); err != nil || !bytes.Equal(enc, b) {
				t.Fatalf("wire %x %v", enc, err)
			}
			wrong := HostToController + ControllerToHost - dir
			if _, err := EncodeMobileGuard(m, wrong); err != ErrWire {
				t.Fatal("encoded wrong direction")
			}
			reject := func(s bool, data []byte, d Direction) {
				t.Helper()
				if x, err := DecodeMobileGuard(s, data, d); err != ErrWire || x != (MobileGuard{}) {
					t.Fatalf("accepted %x (dir %d, string %t)", data, d, s)
				}
			}
			reject(true, b, dir)
			reject(false, b, wrong)
			reject(false, b, 0)
			for n := range b {
				reject(false, b[:n], dir)
			}
			reject(false, append(bytes.Clone(b), 0), dir)
			for _, change := range [][2]byte{{0, 12}, {1, 0}, {1, 2}, {2, 0}, {2, 9}, {2, 255}, {3, 1}} {
				bad := bytes.Clone(b)
				bad[change[0]] = change[1]
				reject(false, bad, dir)
			}
			nonzero := []int{4, 12}
			switch m.Op {
			case OpForegroundChallenge, OpBindTarget:
				nonzero = append(nonzero, 20, 28, 36)
			case OpForegroundReply:
				nonzero = append(nonzero, 20, 28, 36, 44, 52, 60, 68)
			case OpPrepareText:
				nonzero = append(nonzero, 36, 44, 52, 60)
			case OpTextReady, OpTextResult:
				nonzero = append(nonzero, 21)
			}
			for _, start := range nonzero {
				bad := bytes.Clone(b)
				clear(bad[start : start+8])
				reject(false, bad, dir)
			}
		})
	}
	for _, tc := range cases.Invalid {
		if _, err := DecodeMobileGuard(false, tc.bytes(t), tc.dir(t)); err != ErrWire {
			t.Fatal(tc.Name)
		}
	}
}

func TestGuardReplyStatus(t *testing.T) {
	for _, op := range []byte{OpTargetBound, OpTextReady, OpTextResult} {
		m := MobileGuard{Op: op, InputEpoch: 1, RequestSeq: 2}
		if op != OpTargetBound {
			m.Serial = 3
		}
		for status := StatusDenied; status <= StatusUnknown; status++ {
			m.Status = status
			b, err := EncodeMobileGuard(m, HostToController)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := DecodeMobileGuard(false, b, HostToController); err != nil || got != m {
				t.Fatalf("%+v %v", got, err)
			}
			ref, life := m, m
			ref.TargetRef[0] = 1
			life.RemainingMS = 1
			for _, bad := range []MobileGuard{ref, life} {
				if _, err := EncodeMobileGuard(bad, HostToController); err != ErrWire {
					t.Fatalf("accepted stale authority %+v", bad)
				}
			}
		}
		m.Status = 6
		if _, err := EncodeMobileGuard(m, HostToController); err != ErrWire {
			t.Fatal("accepted unknown status")
		}
	}
}
