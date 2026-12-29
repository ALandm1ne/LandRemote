package media

import (
	"encoding/binary"
	"errors"
)

const (
	LeaseQuery byte = iota
	LeaseRunning
	LeasePaused
	LeaseRevoked
	LeaseRebuilding
)

type SourceLease struct {
	State                                       byte
	Reason                                      uint16
	ProbeSeq                                    uint32
	MediaEpoch, SourceRevision, DisplayRevision uint64
}

var ErrSourceLease = errors.New("invalid source lease")

func (l SourceLease) valid() bool {
	if l.MediaEpoch == 0 || l.Reason > 7 {
		return false
	}
	switch l.State {
	case LeaseQuery:
		return l.ProbeSeq != 0 && l.Reason == 0
	case LeaseRunning:
		return l.ProbeSeq != 0 && l.SourceRevision != 0 && l.DisplayRevision != 0
	default:
		return l.State >= LeasePaused && l.State <= LeaseRebuilding
	}
}
func EncodeSourceLease(l SourceLease) ([]byte, error) {
	if !l.valid() {
		return nil, ErrSourceLease
	}
	return binary.Append([]byte{1}, binary.BigEndian, l)
}
func DecodeSourceLease(b []byte) (SourceLease, error) {
	var l SourceLease
	if len(b) != 32 || b[0] != 1 {
		return l, ErrSourceLease
	}
	if _, err := binary.Decode(b[1:], binary.BigEndian, &l); err != nil || !l.valid() {
		return SourceLease{}, ErrSourceLease
	}
	return l, nil
}
