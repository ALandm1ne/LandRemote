package inputwire

import (
	"bytes"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"testing"
)

func TestSASRecord(t *testing.T) {
	const epoch = 0x123456789abcdef0
	record := EncodeSAS(epoch)
	if !bytes.Equal(record, []byte{10, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0}) {
		t.Fatalf("unexpected wire record %x", record)
	}
	if got, err := DecodeSAS(false, record); got != epoch || err != nil {
		t.Fatalf("DecodeSAS = %x, %v", got, err)
	}
	if _, err := DecodeSAS(true, record); err != ErrWire {
		t.Fatalf("string record: %v", err)
	}
	h := input.NewHost(new(inputtest.Memory), nil)
	defer h.Disconnect()
	if err := Dispatch(h, true, false, false, record); err != ErrWire {
		t.Fatalf("ordinary dispatch accepted SAS: %v", err)
	}
	wrong := bytes.Clone(record)
	wrong[0] = MsgHeartbeat
	bad := [][]byte{wrong, EncodeSAS(0), append(bytes.Clone(record), 0)}
	for n := 0; n < len(record); n++ {
		bad = append(bad, record[:n])
	}
	for _, b := range bad {
		if got, err := DecodeSAS(false, b); got != 0 || err != ErrWire {
			t.Errorf("DecodeSAS(%x) = %x, %v", b, got, err)
		}
	}
}

func TestCanonicalRecords(t *testing.T) {
	h := input.NewHost(new(inputtest.Memory), nil)
	defer h.Disconnect()
	f := input.Frame{Epoch: 1, Serial: 2}
	e := StampedEvent{1, input.Event{Kind: input.Relative, X: -1, Y: 2}}
	for _, b := range [][]byte{EncodePresented(f), EncodeInput(e), EncodeHeartbeat(1), EncodeNotPresented(1), EncodeView(input.ViewState{})} {
		for n := 0; n < len(b); n++ {
			if Dispatch(h, true, false, false, b[:n]) != ErrWire {
				t.Fatal("truncated record accepted")
			}
		}
		if Dispatch(h, true, false, false, append(bytes.Clone(b), 0)) != ErrWire || Dispatch(h, false, true, false, b) != ErrRoute || Dispatch(h, true, true, true, b) != ErrWire {
			t.Fatal("record boundary or binding")
		}
	}
	if !bytes.Equal(EncodeInput(e), []byte{2, 0, 0, 0, 0, 0, 0, 0, 1, 4, 0, 0, 0, 255, 255, 255, 255, 0, 0, 0, 2}) {
		t.Fatal("wire layout")
	}
	bad := EncodeInput(e)
	bad[12] = 2
	for _, b := range [][]byte{{MsgView, 2, 0}, bad, {0xff}} {
		if Dispatch(h, true, true, false, b) != ErrWire {
			t.Fatal("non-canonical record")
		}
	}
	game := EncodeView(input.ViewState{Focused: true, Mode: input.Game})
	if Dispatch(h, true, false, false, game) != input.ErrEvent || Dispatch(h, true, false, false, EncodeInput(e)) != input.ErrEvent || Dispatch(h, true, true, false, game) != nil {
		t.Fatal("game capability boundary")
	}
}
