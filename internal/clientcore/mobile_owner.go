package clientcore

import (
	"errors"
	"math"
	"sync"
	"time"
)

var ErrRetired = errors.New("controller: expired or retired owner")

// Object is a process-local serial, never a reusable native handle.
type OwnerKey struct {
	Process                           uint64
	Peer, SID                         string
	Epoch, Attempt, Object, AccessRev uint64
}

type Binding struct {
	Owner                       OwnerKey
	PC, DC, PairGen, ConsentRev uint64
	Deadline                    time.Time
}

type ownerScope struct {
	process   uint64
	peer, sid string
}

func (k OwnerKey) scope() ownerScope { return ownerScope{k.Process, k.Peer, k.SID} }
func (k OwnerKey) valid() bool {
	return k.Process != 0 && k.Peer != "" && k.SID != "" && k.Epoch != 0 && k.Attempt != 0 && k.Object != 0 && k.AccessRev != 0
}

type ownerSlot struct {
	floor                     uint64
	epoch, attempt, accessRev uint64
	latest                    time.Time
	current                   Binding
}

func (s *ownerSlot) observe(k OwnerKey) {
	if k.Epoch > s.epoch {
		s.epoch, s.attempt = k.Epoch, k.Attempt
	} else if k.Epoch == s.epoch {
		s.attempt = max(s.attempt, k.Attempt)
	}
	s.accessRev = max(s.accessRev, k.AccessRev)
}

type OwnerRegistry struct {
	mu     sync.Mutex
	serial uint64
	slots  map[ownerScope]ownerSlot
}

func nextCounter(n uint64) (uint64, error) {
	if n == math.MaxUint64 {
		return 0, ErrRetired
	}
	return n + 1, nil
}

func (r *OwnerRegistry) NextObject() (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next, err := nextCounter(r.serial)
	if err == nil {
		r.serial = next
	}
	return next, err
}

// Bind installs a strictly newer instance. In-flight producers carry the
// original Binding by value, including the exact expiry and consent.
func (r *OwnerRegistry) Bind(b Binding, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := b.Owner
	slot := r.slots[k.scope()]
	old := slot.current.Owner
	if !k.valid() || b.PC == 0 || b.PairGen == 0 || b.ConsentRev == 0 || !now.Before(b.Deadline) ||
		k.Object <= max(slot.floor, old.Object) || k.Epoch < slot.epoch || k.Epoch == slot.epoch && k.Attempt < slot.attempt ||
		k.AccessRev < slot.accessRev || now.Before(slot.latest) {
		return ErrRetired
	}
	if r.slots == nil {
		r.slots = make(map[ownerScope]ownerSlot)
	}
	slot.floor = max(slot.floor, old.Object)
	slot.observe(k)
	slot.latest = now
	slot.current = b
	r.slots[k.scope()] = slot
	r.serial = max(r.serial, k.Object)
	return nil
}

func (r *OwnerRegistry) Current(b Binding, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := b.Owner.scope()
	slot := r.slots[key]
	if b.Owner.Object <= slot.floor || slot.current != b {
		return false
	}
	if !now.Before(b.Deadline) || now.Before(slot.latest) {
		r.retire(b.Owner, b.Owner.Object)
		return false
	}
	slot.latest = now
	r.slots[key] = slot
	return true
}

func (r *OwnerRegistry) Retire(k OwnerKey, object uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retire(k, object)
}

func (r *OwnerRegistry) retire(k OwnerKey, object uint64) bool {
	if !k.valid() {
		return false
	}
	if r.slots == nil {
		r.slots = make(map[ownerScope]ownerSlot)
	}
	scope := k.scope()
	slot := r.slots[scope]
	// Fence even an uninstalled producer. A delayed delete for the old
	// instance must not remove the replacement that won publication.
	slot.floor = max(slot.floor, k.Object)
	slot.observe(k)
	r.serial = max(r.serial, slot.floor)
	matched := slot.current.Owner == k && object == k.Object
	if matched {
		slot.current = Binding{}
	}
	r.slots[scope] = slot
	return matched
}
