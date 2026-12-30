package transfer

import (
	"errors"
	"sync/atomic"
)

// TransferIDs is scoped to one sender in one session epoch. Ordinary sends
// and Prepare share this allocator, independent of the occupied sender slot.
// Bit 63 belongs to clipboard staging. Bit zero encodes the initiator.
type TransferIDs struct {
	counter atomic.Uint64
	viewer  bool
}

func NewTransferIDs(viewer bool) *TransferIDs {
	return &TransferIDs{viewer: viewer}
}

// Reserve burns the ID even if the subsequent operation is rejected.
func (ids *TransferIDs) Reserve() (uint64, error) {
	for {
		n := ids.counter.Load()
		if n >= (1<<62)-1 {
			return 0, errors.New("transfer ID space exhausted")
		}
		if ids.counter.CompareAndSwap(n, n+1) {
			id := (n + 1) << 1
			if ids.viewer {
				id |= 1
			}
			return id, nil
		}
	}
}
