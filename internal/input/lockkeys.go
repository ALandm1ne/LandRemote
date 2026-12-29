package input

import "encoding/binary"

// Additive ordered input-channel record. Existing message IDs 1..5 and their
// lengths do not change. Like key edges, a lock target must prove presentation.
const MsgLockKeys byte = 6

type LockKeys uint8

const (
	CapsLock LockKeys = 1 << iota
	NumLock
	ScrollLock
)

func (k LockKeys) Valid() bool { return k & ^(CapsLock|NumLock|ScrollLock) == 0 }
func EncodeLockKeys(epoch uint64, k LockKeys) []byte {
	return append(binary.BigEndian.AppendUint64([]byte{MsgLockKeys}, epoch), byte(k))
}
func DecodeLockKeys(b []byte) (uint64, LockKeys, error) {
	if len(b) != 10 || b[0] != MsgLockKeys || !LockKeys(b[9]).Valid() {
		return 0, 0, ErrEvent
	}
	return binary.BigEndian.Uint64(b[1:]), LockKeys(b[9]), nil
}

type LockDevice interface {
	SyncLockKeys(LockKeys) error
	RestoreLockKeys() error
}

func (h *Host) restoreLocks() {
	if h.ownsLocks {
		h.ownsLocks = false
		if err := h.device.(LockDevice).RestoreLockKeys(); err != nil {
			// A late retry could overwrite a new connection's lock state.
			h.seen.DeviceFailed = true
		}
	}
}
func (h *Host) SyncLockKeys(epoch uint64, k LockKeys) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.gate(epoch); err != nil {
		return err
	}
	if h.mobile != nil || !k.Valid() {
		return ErrEvent
	}
	if d, ok := h.device.(LockDevice); ok {
		h.ownsLocks = true
		if err := d.SyncLockKeys(k); err != nil {
			return h.deviceRejected()
		}
	}
	return nil
}
