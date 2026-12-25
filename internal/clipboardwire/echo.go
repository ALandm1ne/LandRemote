package clipboardwire

import (
	"sync"
	"time"
)

type applied struct {
	ref    Ref
	origin string
	id     uint64
	hash   [32]byte
	seq    uint32
	at     time.Time
}

// EchoFilter has a bounded two-minute history. A changed, known OS sequence
// distinguishes a fresh user copy even when the bytes are identical.
type EchoFilter struct {
	mu      sync.Mutex
	history []applied
	owned   Ref
}

func (f *EchoFilter) Record(i Item, localSeq uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owned = Ref{}
	f.record(applied{origin: i.Origin, id: i.UpdateID, hash: i.SHA256, seq: localSeq})
}

func (f *EchoFilter) record(a applied) {
	if len(f.history) >= 128 {
		copy(f.history, f.history[1:])
		f.history = f.history[:127]
	}
	a.at = time.Now()
	f.history = append(f.history, a)
}

func (f *EchoFilter) RecordOffer(ref Ref, seq uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owned = ref
	f.record(applied{ref: ref, seq: seq})
}

func (f *EchoFilter) RecordMaterialized(ref Ref, seq uint32, sum [32]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ref != (Ref{}) && f.owned == ref {
		f.record(applied{ref: ref, seq: seq, hash: sum})
	}
}

func (f *EchoFilter) ReleaseOffer(ref Ref) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owned == ref {
		f.owned = Ref{}
	}
}

func (f *EchoFilter) SuppressOffer(ref Ref) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owned == ref {
		return true
	}
	for j := len(f.history) - 1; j >= 0; j-- {
		a := f.history[j]
		if time.Since(a.at) > 2*time.Minute {
			break
		}
		if a.ref.Origin == ref.Origin && a.ref.Generation == ref.Generation && ref.UpdateID <= a.ref.UpdateID {
			return true
		}
	}
	return false
}

func (f *EchoFilter) Suppress(i Item, localSeq uint32) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for j := len(f.history) - 1; j >= 0; j-- {
		a := f.history[j]
		if time.Since(a.at) > 2*time.Minute {
			break
		}
		if i.Origin != "" && i.Origin == a.origin && i.UpdateID != 0 && i.UpdateID <= a.id {
			return true
		}
		if localSeq != 0 && a.seq != 0 {
			if localSeq == a.seq {
				return true
			}
			continue
		}
		if i.SHA256 != ([32]byte{}) && i.SHA256 == a.hash {
			return true
		}
	}
	return false
}
