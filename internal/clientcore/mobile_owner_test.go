package clientcore

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func ownerTestBinding(object uint64, now time.Time) Binding {
	return Binding{
		Owner: OwnerKey{Process: 1, Peer: "host", SID: "session", Epoch: 5, Attempt: 2, Object: object, AccessRev: 8},
		PC:    3, DC: 4, PairGen: 5, ConsentRev: 6, Deadline: now.Add(time.Second),
	}
}

func TestRetiredOwner(t *testing.T) {
	now := time.Unix(100, 0)
	var registry OwnerRegistry
	// A producer can be cancelled before publication. Its in-flight bind
	// and any older one must fail even though no original slot existed.
	early := ownerTestBinding(4, now)
	if registry.Retire(early.Owner, 4) {
		t.Fatal("deleted an unpublished owner")
	}
	for _, n := range []uint64{4, 3} {
		if err := registry.Bind(ownerTestBinding(n, now), now); !errors.Is(err, ErrRetired) {
			t.Fatalf("late publish %d: %v", n, err)
		}
	}
	id, err := registry.NextObject()
	if err != nil || id != 5 {
		t.Fatalf("next object %d, %v", id, err)
	}
	current := ownerTestBinding(id, now)
	if err := registry.Bind(current, now); err != nil {
		t.Fatal(err)
	}
	if registry.Retire(early.Owner, 4) || !registry.Current(current, now) {
		t.Fatal("late delete affected replacement")
	}
	// A failed compare must advance the floor but preserve the exact slot
	// for the owner that will complete teardown.
	if registry.Retire(current.Owner, 4) || registry.Current(current, now) {
		t.Fatal("failed compare skipped floor")
	}
	if !registry.Retire(current.Owner, 5) || registry.Retire(current.Owner, 5) {
		t.Fatal("compare-and-delete was not exact")
	}
	if err := registry.Bind(current, now); !errors.Is(err, ErrRetired) {
		t.Fatal("retired owner resurrected")
	}
	other := current
	other.Owner.SID = "independent"
	if err := registry.Bind(other, now); err != nil {
		t.Fatalf("unrelated session: %v", err)
	}
}

func TestOwnerBindingAndExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	var registry OwnerRegistry
	b := ownerTestBinding(1, now)
	if err := registry.Bind(b, now); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Binding){
		func(v *Binding) { v.PC++ }, func(v *Binding) { v.DC++ }, func(v *Binding) { v.PairGen++ },
		func(v *Binding) { v.ConsentRev++ }, func(v *Binding) { v.Deadline = v.Deadline.Add(time.Second) },
		func(v *Binding) { v.Owner.Process++ }, func(v *Binding) { v.Owner.SID += "2" },
		func(v *Binding) { v.Owner.Peer += "2" }, func(v *Binding) { v.Owner.Epoch++ },
		func(v *Binding) { v.Owner.Attempt++ }, func(v *Binding) { v.Owner.Object++ },
		func(v *Binding) { v.Owner.AccessRev++ },
	} {
		fake := b
		change(&fake)
		if registry.Current(fake, now) {
			t.Errorf("accepted a different binding %+v", fake)
		}
	}
	for _, change := range []func(*OwnerKey){
		func(v *OwnerKey) { v.Epoch-- }, func(v *OwnerKey) { v.Attempt-- }, func(v *OwnerKey) { v.AccessRev-- },
	} {
		stale := b
		stale.Owner.Object++
		change(&stale.Owner)
		if err := registry.Bind(stale, now); !errors.Is(err, ErrRetired) {
			t.Errorf("accepted stale binding %+v", stale)
		}
	}
	if !registry.Current(b, b.Deadline.Add(-time.Nanosecond)) || registry.Current(b, b.Deadline) || registry.Current(b, now) {
		t.Fatal("deadline equality or clock rollback retained expired binding")
	}
	b.Owner.Object++
	if err := registry.Bind(b, b.Deadline); !errors.Is(err, ErrRetired) {
		t.Fatal("bound at deadline")
	}
}

func TestOwnerCounterExhausted(t *testing.T) {
	r := OwnerRegistry{serial: math.MaxUint64 - 1}
	if id, err := r.NextObject(); err != nil || id != math.MaxUint64 {
		t.Fatalf("final id %d, %v", id, err)
	}
	for range 2 {
		if id, err := r.NextObject(); !errors.Is(err, ErrRetired) || id != 0 || r.serial != math.MaxUint64 {
			t.Fatalf("counter wrapped: id %d serial %d error %v", id, r.serial, err)
		}
	}
}

func TestOwnerFencesPersistAcrossDeletion(t *testing.T) {
	var r OwnerRegistry
	now := time.Unix(100, 0)
	b := ownerTestBinding(1, now)
	if r.Bind(b, now) != nil || !r.Current(b, now.Add(time.Millisecond)) || r.Current(b, now) {
		t.Fatal("clock rollback retained authority")
	}
	for _, change := range []func(*OwnerKey){
		func(k *OwnerKey) { k.Epoch-- }, func(k *OwnerKey) { k.Attempt-- }, func(k *OwnerKey) { k.AccessRev-- },
	} {
		stale := b
		stale.Owner.Object++
		change(&stale.Owner)
		if r.Bind(stale, now.Add(time.Second/2)) == nil {
			t.Fatal("rebound retired generation")
		}
	}
}

func TestConcurrentOwnerRetirement(t *testing.T) {
	var r OwnerRegistry
	now := time.Unix(100, 0)
	old, next := ownerTestBinding(1, now), ownerTestBinding(2, now)
	if err := r.Bind(old, now); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			r.Retire(old.Owner, old.Owner.Object)
			if r.Current(old, now) {
				t.Error("retired producer remained current")
			}
		})
	}
	close(start)
	if err := r.Bind(next, now); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if !r.Current(next, now) {
		t.Fatal("replacement was retired by stale producer")
	}
}
