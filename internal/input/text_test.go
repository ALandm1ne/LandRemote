package input_test

import (
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"testing"
	"time"
)

func TestTextGuardSingleSlot(t *testing.T) {
	guard := input.NewTextGuard(new(input.TextLimit), inputwire.ValidateInteractiveTextInput)
	now := time.Now()
	ref, status := guard.BindTarget(now, 9)
	if status != input.TextOK || ref == [16]byte{} {
		t.Fatal("bind")
	}
	if _, s := guard.BindTarget(now, 9); s == input.TextOK {
		t.Fatal("double bind")
	}
	p := input.TextPreparation{Request: 1, Serial: 1, Bytes: 4, Units: 2}
	if ms, s := guard.PrepareText(now, 9, ref, p); ms != 500 || s != input.TextOK {
		t.Fatal("prepare")
	}
	p.Serial++
	if _, s := guard.PrepareText(now, 9, ref, p); s == input.TextOK {
		t.Fatal("double prepare")
	}
	if _, s := guard.Consume(now, 9, 1, []byte("abcd")); s != input.TextRestricted {
		t.Fatal("units")
	}
	if _, s := guard.Consume(now, 9, 1, []byte("🙂")); s == input.TextOK {
		t.Fatal("reused")
	}
	if _, s := guard.PrepareText(now, 9, ref, p); s != input.TextOK {
		t.Fatal("second prepare")
	}
	if _, s := guard.Consume(now.Add(input.CommitLifetime), 9, 2, []byte("🙂")); s != input.TextExpired {
		t.Fatal("expired")
	}
	if !guard.CancelTarget(ref) || guard.CancelTarget(ref) {
		t.Fatal("cancel")
	}
	ref, status = guard.BindTarget(now, 10)
	p.Serial++
	if _, s := guard.PrepareText(now.Add(input.TargetLifetime), 10, ref, p); status != 0 || s != input.TextExpired {
		t.Fatal("binding expiry")
	}
}
