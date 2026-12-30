package inputwire

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

type gameVector struct {
	route  GameRoute
	record GameRecord
	wire   []byte
}

// Independent body bytes and op numbers catch paired encoder/decoder errors.
func gamingVectors() []gameVector {
	const (
		req        = "000000000000000a"
		p          = "000000000000001100000000000000120000000000000013aa0000000000000000000000000000bb"
		m          = "00000007fffffff000007fffffffffff"
		connection = "0000000000000014"
		device     = connection + "0000000000000015"
		state      = "a101ff0280007fffffff000201020304"
		binding    = "00000000000000010000000200000000000000030000000000000004" +
			"0000000000000005000000000000000600000000000000070000000000000008" +
			"0000000000000009000000000000000a000000000000000b000000000000000c"
	)
	proof := input.GameProof{PresentID: 17, AUSeq: 18, TagSerial: 19, TagProof: [16]byte{0xaa, 15: 0xbb}}
	motion := input.GameMotion{Segment: 7, CumX: 0xfffffff0, CumY: 32767, SampleTimeUs: 0xffffffff}
	pad := input.GamepadState{Buttons: 0xa101, LT: 255, RT: 2, LX: -32768, LY: 32767, RX: -1, RY: 2, ButtonRevision: 0x01020304}
	var vectors []gameVector
	add := func(code uint16, dir GameDirection, r GameRecord, body string) {
		route := GameRoute{Label: Label, Direction: dir}
		if code>>8 == 0x47 {
			route.Label = GameLabel
		}
		if r.Op != GameOpen {
			r.LeaseID, r.Generation = 0x0102030405060708, 1
		}
		r.Seq = 3
		header := fmt.Sprintf("%02x01%02x%02x%016x%016x%016x%016x", code>>8, byte(code), r.Slot, r.LeaseID, r.Generation, r.Seq, r.Q)
		wire, err := hex.DecodeString(header + body)
		if err != nil {
			panic(err)
		}
		vectors = append(vectors, gameVector{route, r, wire})
	}
	add(0x0c01, GameToHost, GameRecord{Op: GameOpen, Slot: 255, RequestID: 10, Mask: 3, MouseHz: 1000,
		Gain: input.GameGain{X: 65536, Y: 262144, InvertY: true}}, req+"0303e8000100000004000001")
	add(0x0c02, GameToViewer, GameRecord{Op: GamePrepared, Slot: 255, RequestID: 10, TagEpoch: 11, Mask: 3, MouseHz: 500}, req+"000000000000000b0301f4")
	add(0x0c03, GameToViewer, GameRecord{Op: GameReject, Slot: 255, RequestID: 10, Reason: GamePolicy}, req+"000d")
	add(0x0c04, GameToViewer, GameRecord{Op: GameChallenge, Slot: 255, Q: 3}, "")
	add(0x0c05, GameToHost, GameRecord{Op: GameProve, Slot: 255, Q: 2, Binding: GameBinding{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, Proof: proof}, binding+p)
	add(0x0c06, GameToViewer, GameRecord{Op: GamePermit, Slot: 255, Q: 2, Proof: input.GameProof{PresentID: 17, TagSerial: 19}}, "00000000000000110000000000000013")
	add(0x0c07, GameToHost, GameRecord{Op: GameMotionFence, Slot: 255, Q: 2, Proof: proof, Motion: motion,
		TerminalFastSeq: 512, Edge: input.Event{Kind: input.Button, Down: true, Code: 5}, NextSegment: 8}, p+m+"000000000000020002010005000000000000000000000008")
	add(0x0c08, GameToHost, GameRecord{Op: GameClose, Slot: 255, Reason: GameUserEscape}, "0001")
	add(0x0c09, GameToViewer, GameRecord{Op: GameClosed, Slot: 255, Reason: GameUserEscape, Result: 2}, "000102")
	add(0x0c0a, GameToHost, GameRecord{Op: GameAttach, Slot: 255, Q: 2, RequestID: 10, Proof: proof, ConnectionGen: 20, Target: GameTargetX360, PadHz: 250}, req+p+connection+"0100fa")
	add(0x0c0b, GameToViewer, GameRecord{Op: GameAttached, Q: 2, RequestID: 10, ConnectionGen: 20, PadHz: 125}, req+connection+"007d")
	add(0x0c0c, GameToHost, GameRecord{Op: GamePadEdge, Q: 2, Proof: proof, ConnectionGen: 20, Pad: pad}, p+connection+state)
	add(0x0c0d, GameToHost, GameRecord{Op: GameDetach, ConnectionGen: 20, Reason: GameRevoked}, connection+"0006")
	add(0x0c0e, GameToViewer, GameRecord{Op: GameDetached, ConnectionGen: 20, Result: 1}, connection+"01")
	add(0x0c0f, GameToHost, GameRecord{Op: GameArmFeedback, Q: 2, RequestID: 10, Proof: proof, ConnectionGen: 20, FeedbackGen: 21}, req+p+device)
	add(0x0c10, GameToViewer, GameRecord{Op: GameFeedbackArmed, Q: 2, RequestID: 10, ConnectionGen: 20, FeedbackGen: 21}, req+device)
	add(0x0c11, GameToViewer, GameRecord{Op: GameFeedbackStop, ConnectionGen: 20, FeedbackGen: 21, FeedbackSeq: 22, Reason: GameFeedbackLimit}, device+"00000000000000160012")
	add(0x0c12, GameToHost, GameRecord{Op: GameDisarmFeedback, ConnectionGen: 20, FeedbackGen: 21, Reason: GameFocus}, device+"0002")
	add(0x0c13, GameToHost, GameRecord{Op: GameStopObserved, ConnectionGen: 20, FeedbackGen: 21, FeedbackSeq: 22, Result: 2}, device+"000000000000001602")
	add(0x4701, GameToHost, GameRecord{Op: GameMotion, Slot: 255, Q: 2, Proof: proof, Motion: motion}, p+m)
	add(0x4702, GameToHost, GameRecord{Op: GamePadState, Q: 2, Proof: proof, ConnectionGen: 20, Pad: pad}, p+connection+state)
	add(0x4703, GameToViewer, GameRecord{Op: GameMotor, Q: 2, ConnectionGen: 20, FeedbackGen: 21, Low: 16383, High: 1, DurationMS: 150}, device+"3fff000100960000")
	return vectors
}

func TestGamingRecords(t *testing.T) {
	host := input.NewHost(new(inputtest.Memory), nil)
	defer host.Disconnect()
	for _, v := range gamingVectors() {
		t.Run(fmt.Sprintf("%04x", v.record.Op), func(t *testing.T) {
			b := bytes.Repeat([]byte{0xff}, MaxGameControl)
			got, err := EncodeGame(b[:0], v.route, v.record)
			if err != nil || !bytes.Equal(got, v.wire) || &got[0] != &b[0] {
				t.Fatalf("encoded %x (%v), want %x", got, err, v.wire)
			}
			m, err := DecodeGame(v.route, false, got)
			clear(got)
			if err != nil || m != v.record {
				t.Fatalf("decoded %+v (%v), want %+v", m, err, v.record)
			}
			if err := Dispatch(host, true, true, false, v.wire); err != ErrWire {
				t.Fatalf("legacy dispatch accepted game data: %v", err)
			}
			if _, err := EncodeGame(b[:0:len(v.wire)-1], v.route, m); err != ErrWire {
				t.Error("short destination accepted")
			}
			for n := range v.wire {
				if _, err := DecodeGame(v.route, false, v.wire[:n]); err == nil {
					t.Fatalf("truncation accepted at %d", n)
				}
			}
			if _, err := DecodeGame(v.route, false, append(bytes.Clone(v.wire), 0)); err == nil {
				t.Error("trailing zero accepted")
			}
			if _, err := DecodeGame(v.route, true, v.wire); err == nil {
				t.Error("text frame accepted")
			}
			for _, wrong := range []GameRoute{{}, {Label: v.route.Label, Direction: 3}, {Label: v.route.Label, Direction: v.route.Direction, Slots: 5},
				{Label: otherGameLabel(v.route.Label), Direction: v.route.Direction}} {
				if _, err := DecodeGame(wrong, false, v.wire); err != ErrRoute {
					t.Errorf("bad route %+v: %v", wrong, err)
				}
			}
			reverse := v.route
			reverse.Direction ^= GameToHost | GameToViewer
			_, err = DecodeGame(reverse, false, v.wire)
			both := m.Op == GameClose || m.Op == GameClosed || m.Op == GameDetach
			if (err == nil) != both {
				t.Errorf("reverse direction: %v", err)
			}
			for _, offset := range []int{0, 1, 2, 3} {
				bad := bytes.Clone(v.wire)
				bad[offset] = 4
				if offset == 2 {
					bad[offset] = 0xff
				}
				if _, err := DecodeGame(v.route, false, bad); err == nil {
					t.Errorf("invalid byte accepted at %d", offset)
				}
			}
			for _, offset := range []int{4, 12, 20, 28} {
				bad := bytes.Clone(v.wire)
				if be.Uint64(bad[offset:]) == 0 {
					bad[offset+7] = 1
				} else {
					clear(bad[offset : offset+8])
				}
				if _, err := DecodeGame(v.route, false, bad); err == nil {
					t.Errorf("invalid identity accepted at %d", offset)
				}
			}
		})
	}
}

func otherGameLabel(label string) string {
	if label == Label {
		return GameLabel
	}
	return Label
}

func TestGamingNoAllocations(t *testing.T) {
	for _, v := range gamingVectors() {
		var b [MaxGameControl]byte
		if n := testing.AllocsPerRun(100, func() {
			data, err := EncodeGame(b[:], v.route, v.record)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeGame(v.route, false, data)
			if err != nil || got != v.record {
				t.Fatal("round trip")
			}
		}); n != 0 {
			t.Errorf("op %04x allocated %v times per round trip", v.record.Op, n)
		}
	}
}

func TestGamingMalformedBodies(t *testing.T) {
	vectors := make(map[GameOp]gameVector)
	for _, v := range gamingVectors() {
		vectors[v.record.Op] = v
	}
	for _, tc := range []struct {
		op     GameOp
		offset int // relative to the body
		value  string
	}{
		{GameOpen, 7, "00"}, {GameOpen, 8, "00"}, {GameOpen, 8, "04"}, {GameOpen, 8, "02"},
		{GameOpen, 9, "00fa"}, {GameOpen, 11, "00003fff"}, {GameOpen, 15, "00040001"}, {GameOpen, 19, "02"},
		{GamePrepared, 15, "00"}, {GamePrepared, 16, "02"}, {GameReject, 8, "0013"},
		{GameProve, 11, "00"}, {GameProve, 91, "00"}, {GameProve, 99, "00"}, {GamePermit, 15, "00"},
		{GameMotionFence, 43, "00"}, {GameMotionFence, 44, "80000000"}, {GameMotionFence, 48, "00008000"},
		{GameMotionFence, 62, "0000"}, {GameMotionFence, 63, "01"}, {GameMotionFence, 64, "04"},
		{GameMotionFence, 65, "02"}, {GameMotionFence, 67, "06"}, {GameMotionFence, 68, "01"},
		{GameMotionFence, 76, "00000000"}, {GameMotionFence, 79, "09"},
		{GameClosed, 2, "03"}, {GameAttach, 55, "00"}, {GameAttach, 56, "02"}, {GameAttach, 57, "03e8"},
		{GameAttached, 16, "0000"}, {GamePadEdge, 48, "0400"}, {GamePadEdge, 48, "0003"}, {GamePadEdge, 48, "000c"},
		{GamePadEdge, 60, "00000000"}, {GameDetached, 8, "03"}, {GameArmFeedback, 63, "00"},
		{GameFeedbackArmed, 15, "00"}, {GameFeedbackStop, 23, "00"}, {GameDisarmFeedback, 15, "00"},
		{GameStopObserved, 24, "03"}, {GameMotion, 7, "00"}, {GameMotion, 15, "00"}, {GameMotion, 23, "00"},
		{GameMotion, 24, "00000000000000000000000000000000"}, {GameMotion, 44, "ffff8000"},
		{GamePadState, 47, "00"}, {GamePadState, 48, "0800"}, {GamePadState, 60, "00000000"},
		{GameMotor, 15, "00"}, {GameMotor, 16, "4000"}, {GameMotor, 18, "4000"}, {GameMotor, 20, "0000"},
		{GameMotor, 20, "0097"}, {GameMotor, 23, "01"}, {GameMotor, 16, "00000000"},
	} {
		v := vectors[tc.op]
		raw := bytes.Clone(v.wire)
		change, err := hex.DecodeString(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		copy(raw[gameHeader+tc.offset:], change)
		if _, err := DecodeGame(v.route, false, raw); err != ErrWire {
			t.Errorf("accepted malformed op %04x offset %d value %s", tc.op, tc.offset, tc.value)
		}
	}
	for _, op := range []GameOp{GameClose, GameDetach, GameFeedbackStop, GameDisarmFeedback} {
		v := vectors[op]
		bad := bytes.Clone(v.wire)
		be.PutUint16(bad[len(bad)-2:], 0xffff)
		m, err := DecodeGame(v.route, false, bad)
		v.record.Reason = 0xffff
		if err != ErrWire || m != v.record {
			t.Errorf("lost stop identity on invalid reason, op %04x", op)
		}
	}
}

func TestGamingAlternates(t *testing.T) {
	for _, v := range gamingVectors() {
		check := func(m GameRecord, valid bool) {
			t.Helper()
			var dst [MaxGameControl]byte
			b, err := EncodeGame(dst[:], v.route, m)
			if (err == nil) != valid {
				t.Fatalf("valid=%v for %+v: %v", valid, m, err)
			}
			if valid {
				got, err := DecodeGame(v.route, false, b)
				if err != nil || got != m {
					t.Fatalf("round trip %+v: %+v, %v", m, got, err)
				}
			}
		}
		m := v.record
		switch m.Op {
		case GameOpen, GamePrepared:
			m.Mask, m.MouseHz, m.Gain = GameMaskGamepad, 0, input.GameGain{}
			check(m, true)
		case GameReject:
			m.Slot = 0
			check(m, true) // rejected Arm
			m.LeaseID, m.Generation = 0, 0
			check(m, false)
			m.Slot = GameRootSlot
			check(m, true) // rejected Open
		case GameMotion:
			m.Seq = 513
			check(m, false)
			m.Seq = 1
			m.Edge = input.Event{Kind: input.Button, Code: 1}
			check(m, false)
		case GameMotionFence:
			m.TerminalFastSeq, m.Motion.CumX, m.Motion.CumY = 0, 0, 0
			for _, e := range []input.Event{{}, {Kind: input.Wheel, X: -1200, Y: 1200}, {Kind: input.Key, Code: 0xe1}, {Kind: input.Button, Code: 1}} {
				m.Edge = e
				check(m, true)
			}
			for _, e := range []input.Event{{Kind: input.Absolute, X: 1}, {Kind: input.Relative}, {Kind: input.Wheel},
				{Kind: input.Wheel, Y: -1201}, {Kind: input.Key, Code: 256}, {Kind: input.Button, Code: 6}} {
				m.Edge = e
				check(m, false)
			}
			m.Edge = input.Event{}
			m.Motion.Segment, m.NextSegment = ^uint32(0), 0
			check(m, false)
		case GamePadState:
			m.Pad = input.GamepadState{}
			check(m, true)
		case GameMotor:
			m.Low, m.High, m.DurationMS, m.Q = 0, 0, 0, 0
			check(m, true)
		}
		if v.record.Slot != 0 {
			continue
		}
		m = v.record
		m.Slot = 1
		check(m, false)
		v.route.Slots = 4
		for m.Slot = 0; m.Slot < 4; m.Slot++ {
			check(m, true)
		}
		check(m, false)
	}
}

func FuzzGamingRecord(f *testing.F) {
	for _, v := range gamingVectors() {
		d := byte(v.route.Direction)
		f.Add(d, v.wire)
		f.Add(d^3, v.wire)
		f.Add(d, v.wire[:len(v.wire)-1])
		f.Add(d, append(bytes.Clone(v.wire), 0))
		bad := bytes.Clone(v.wire)
		clear(bad[12:20])
		f.Add(d, bad)
		extreme := bytes.Clone(v.wire)
		for i := 12; i < 28; i++ {
			extreme[i] = 0xff
		}
		f.Add(d, extreme)
	}
	f.Fuzz(func(t *testing.T, direction byte, raw []byte) {
		var dst [MaxGameControl]byte
		for _, label := range []string{Label, GameLabel} {
			route := GameRoute{Label: label, Direction: GameDirection(direction), Slots: 4}
			m, err := DecodeGame(route, false, raw)
			if err != nil {
				continue
			}
			b, err := EncodeGame(dst[:], route, m)
			if err != nil || !bytes.Equal(raw, b) {
				t.Fatalf("noncanonical accepted record %x: %x, %v", raw, b, err)
			}
			if _, err := DecodeGame(route, true, raw); err == nil {
				t.Fatal("accepted as text")
			}
		}
	})
}
