// Package inputwire defines the bounded binary records of the ordered input channel.
package inputwire

import (
	"encoding/binary"
	"errors"
	"landremote/internal/input"
)

const Label = "landremote-input-v1"
const MsgSAS byte = 10
const (
	MsgPresented byte = iota + 1
	MsgInput
	MsgHeartbeat
	MsgNotPresented
	MsgView
)

var (
	ErrWire  = errors.New("input: malformed message")
	ErrRoute = errors.New("input: channel or route not verified")
	be       = binary.BigEndian
)

type StampedEvent struct {
	Epoch uint64
	Event input.Event
}

func bit(b bool) byte {
	if b {
		return 1
	}
	return 0
}
func EncodePresented(f input.Frame) []byte {
	b := make([]byte, 33)
	b[0] = MsgPresented
	be.PutUint64(b[1:], f.Epoch)
	be.PutUint64(b[9:], f.Serial)
	copy(b[17:], f.Proof[:])
	return b
}
func EncodeInput(s StampedEvent) []byte {
	b := make([]byte, 21)
	b[0] = MsgInput
	be.PutUint64(b[1:], s.Epoch)
	e := s.Event
	b[9] = byte(e.Kind)
	be.PutUint16(b[10:], e.Code)
	b[12] = bit(e.Down)
	be.PutUint32(b[13:], uint32(e.X))
	be.PutUint32(b[17:], uint32(e.Y))
	return b
}
func EncodeHeartbeat(epoch uint64) []byte    { return be.AppendUint64([]byte{MsgHeartbeat}, epoch) }
func EncodeNotPresented(epoch uint64) []byte { return be.AppendUint64([]byte{MsgNotPresented}, epoch) }
func EncodeView(v input.ViewState) []byte    { return []byte{MsgView, bit(v.Focused), byte(v.Mode)} }

func EncodeSAS(epoch uint64) []byte { return be.AppendUint64([]byte{MsgSAS}, epoch) }

func DecodeSAS(isString bool, b []byte) (uint64, error) {
	if isString || len(b) != 9 || b[0] != MsgSAS {
		return 0, ErrWire
	}
	epoch := be.Uint64(b[1:])
	if epoch == 0 {
		return 0, ErrWire
	}
	return epoch, nil
}

// Only the session owner can attest the binding. No message can grant control.
func Dispatch(h *input.Host, verified, allowGame, isString bool, b []byte) error {
	if !verified || h == nil {
		return ErrRoute
	}
	if isString || len(b) == 0 {
		return ErrWire
	}
	switch b[0] {
	case MsgPresented:
		if len(b) == 33 {
			return h.Presented(input.Frame{Epoch: be.Uint64(b[1:]), Serial: be.Uint64(b[9:]), Proof: [16]byte(b[17:])})
		}
	case MsgInput:
		if len(b) == 21 && b[12] <= 1 {
			e := input.Event{Kind: input.Kind(b[9]), Code: be.Uint16(b[10:]), Down: b[12] == 1, X: int32(be.Uint32(b[13:])), Y: int32(be.Uint32(b[17:]))}
			if !allowGame && e.Kind == input.Relative {
				return input.ErrEvent
			}
			return h.Input(be.Uint64(b[1:]), e)
		}
	case MsgView:
		if len(b) == 3 && b[1] <= 1 {
			v := input.ViewState{Focused: b[1] == 1, Mode: input.Mode(b[2])}
			if !allowGame && v.Mode == input.Game {
				return input.ErrEvent
			}
			return h.SetView(v)
		}
	case MsgHeartbeat:
		if len(b) == 9 {
			return h.Heartbeat(be.Uint64(b[1:]))
		}
	case MsgNotPresented:
		if len(b) == 9 {
			return h.NotPresented(be.Uint64(b[1:]))
		}
	}
	return ErrWire
}
