package inputwire

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestGamingSharedReceiverLimits(t *testing.T) {
	now := time.Now()
	route := GameRoute{Label: Label, Direction: GameToHost}
	r := NewGameReceiver(4, route)
	for range 80 {
		if _, ok, err := r.ReceiveGame(now, 3, Label, true, nil, 500, 250); ok || err != nil {
			t.Fatal("old epoch charged the current reader")
		}
	}
	for i := range 65 {
		if _, ok, err := r.ReceiveGame(now, 4, GameLabel, false, []byte{0x47}, 500, 250); ok || (err != nil) != (i == 64) {
			t.Fatalf("malformed fast frame %d, ok=%v err=%v", i, ok, err)
		}
	}
	for _, v := range gamingVectors() {
		if v.record.Op != GameMotion {
			continue
		}
		if _, ok, err := r.ReceiveGame(now, 4, GameLabel, false, v.wire, 500, 250); ok || err == nil {
			t.Fatal("reader continued after reject flood")
		}
		r = NewGameReceiver(4, route)
		for i := range 17 {
			if _, ok, err := r.ReceiveGame(now, 4, GameLabel, false, v.wire, 500, 250); ok != (i < 16) || err != nil {
				t.Fatalf("burst %d, ok=%v err=%v", i, ok, err)
			}
		}
		if _, ok, err := r.ReceiveGame(now.Add(2*time.Millisecond), 4, GameLabel, false, v.wire, 500, 250); !ok || err != nil {
			t.Fatal("missing rate refill")
		}
	}
}

func TestGamingOrderAcrossDevices(t *testing.T) {
	route := GameRoute{Label: Label, Direction: GameToHost}
	w := NewGameWriter(5, route)
	r := NewGameReceiver(5, route)
	if _, ok, err := r.Receive(4, true, nil); ok || err != nil {
		t.Fatal("old callback affected the connection")
	}
	var ids uint64
	for _, v := range gamingVectors() {
		if v.route != route {
			continue
		}
		ids++
		want := v.record
		want.Seq = ids
		seq, err := w.Send(5, v.record, func(b []byte) error {
			got, ok, err := r.Receive(5, false, b)
			if err != nil || !ok || got != want {
				t.Fatalf("op %04x: %+v, accepted=%v, err=%v", want.Op, got, ok, err)
			}
			dup := bytes.Clone(b)
			clear(b)
			if got, ok, err = r.Receive(5, false, dup); err != nil || ok || got != (GameRecord{}) {
				t.Fatal("duplicate reentered application or history aliases the receive buffer")
			}
			return nil
		})
		if err != nil || seq != ids {
			t.Fatalf("lost shared order: %d, %v", seq, err)
		}
	}
}

func TestGamingHistoryAndLatch(t *testing.T) {
	route := GameRoute{Label: Label, Direction: GameToViewer}
	record := func(seq uint64) []byte {
		var b [MaxGameControl]byte
		raw, err := EncodeGame(b[:], route, GameRecord{Op: GameChallenge, Slot: GameRootSlot, LeaseID: 7, Generation: 9, Seq: seq, Q: seq})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	r := NewGameReceiver(1, route)
	for seq := uint64(1); seq <= 33; seq++ {
		if _, ok, err := r.Receive(1, false, record(seq)); !ok || err != nil {
			t.Fatal(seq, err)
		}
	}
	for _, n := range []uint64{1, 2} {
		b := record(n)
		b[11]++ // conflicting lease for the same sequence
		if _, ok, err := r.Receive(1, false, b); ok || (err != nil) != (n == 2) {
			t.Fatalf("history boundary %d, accepted=%v, err=%v", n, ok, err)
		}
	}
	if _, ok, err := r.Receive(1, false, record(34)); ok || err == nil {
		t.Fatal("conflict did not latch")
	}
	for _, bad := range [][]byte{record(2), record(1)[:35], record(1)[:0]} {
		r := NewGameReceiver(2, route)
		for _, b := range [][]byte{bad, record(1)} {
			if _, ok, err := r.Receive(2, false, b); ok || err == nil {
				t.Fatal("gap or malformed control did not latch")
			}
		}
	}
}

func TestGamingWriterFailure(t *testing.T) {
	route := GameRoute{Label: Label, Direction: GameToViewer}
	w := NewGameWriter(1, route)
	m := GameRecord{Op: GameChallenge, Slot: GameRootSlot, LeaseID: 7, Generation: 9}
	fail := errors.New("write failed")
	calls := 0
	send := func(b []byte) error {
		calls++
		got, err := DecodeGame(route, false, b)
		if err != nil || got.Q != 1 || got.Seq != 1 {
			t.Fatalf("challenge number %+v, %v", got, err)
		}
		return fail
	}
	if _, err := w.Send(2, m, send); err != ErrRoute {
		t.Fatal("wrong connection")
	}
	if _, err := w.Send(1, GameRecord{}, send); err == nil {
		t.Fatal("accepted invalid op")
	}
	if _, err := w.Send(1, m, send); err != fail {
		t.Fatal("failed send not reported")
	}
	if _, err := w.Send(1, m, send); err == nil || calls != 1 {
		t.Fatal("continued after losing a reliable record")
	}
	w = NewGameWriter(2, route)
	w.last = ^uint64(0)
	if _, err := w.Send(2, m, send); err == nil || calls != 1 {
		t.Fatal("wrapped sequence")
	}
}
