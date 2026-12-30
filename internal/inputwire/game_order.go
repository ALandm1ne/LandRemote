package inputwire

import (
	"bytes"

	"landremote/internal/input"
)

// GameReceiver belongs to one serial reader for one connection and direction.
// Kinds 1-11 keep their existing dispatch and do not consume reliable game
// sequence numbers. ReceiveGame handles both reliable and fast messages.
type GameReceiver struct {
	epoch, last uint64
	route       GameRoute
	budget      input.GameBudget
	failed      bool
	history     [32]struct {
		data [MaxGameControl]byte
		n    int
	}
}

func NewGameReceiver(epoch uint64, route GameRoute) *GameReceiver {
	return &GameReceiver{epoch: epoch, route: route}
}

// Receive records reliable transport order before the session checks the current lease
// or queues an action. A duplicate or old connection callback returns false
// without consuming a number. Any error is terminal for this reader. As in
// DecodeGame, a stop with an unknown reason may still require local cleanup.
func (r *GameReceiver) Receive(epoch uint64, isString bool, b []byte) (GameRecord, bool, error) {
	if r.epoch == 0 || r.route.Label != Label {
		return GameRecord{}, false, ErrRoute
	}
	if epoch != r.epoch {
		return GameRecord{}, false, nil
	}
	if r.failed {
		return GameRecord{}, false, ErrWire
	}
	m, err := DecodeGame(r.route, isString, b)
	if err != nil {
		r.failed = true
		return m, false, err
	}
	h := &r.history[m.Seq%uint64(len(r.history))]
	if m.Seq <= r.last {
		if r.last-m.Seq >= uint64(len(r.history)) || bytes.Equal(h.data[:h.n], b) {
			return GameRecord{}, false, nil
		}
		r.failed = true
		return GameRecord{}, false, ErrWire
	}
	if m.Seq != r.last+1 {
		r.failed = true
		return GameRecord{}, false, ErrWire
	}
	r.last = m.Seq
	h.n = copy(h.data[:], b)
	return m, true, nil
}

// GameWriter is owned by one serial writer for the entire connection. Never
// reset it across leases or when attaching a new controller.
type GameWriter struct {
	epoch, last uint64
	route       GameRoute
	failed      bool
	buf         [MaxGameControl]byte
}

func NewGameWriter(epoch uint64, route GameRoute) *GameWriter {
	return &GameWriter{epoch: epoch, route: route}
}

// Send assigns Seq (and Q for a Challenge) at dequeue. send must consume the
// bytes synchronously. An unsuccessful send permanently closes this writer.
func (w *GameWriter) Send(epoch uint64, m GameRecord, send func([]byte) error) (uint64, error) {
	if epoch == 0 || epoch != w.epoch || w.route.Label != Label || send == nil {
		return 0, ErrRoute
	}
	if w.failed || w.last == ^uint64(0) {
		return 0, ErrWire
	}
	m.Seq = w.last + 1
	if m.Op == GameChallenge {
		m.Q = m.Seq
	}
	b, err := EncodeGame(w.buf[:], w.route, m)
	if err != nil {
		return 0, err
	}
	w.failed = true // also fail closed on panic or reentry
	if err := send(b); err != nil {
		return 0, err
	}
	w.last, w.failed = m.Seq, false
	return w.last, nil
}
