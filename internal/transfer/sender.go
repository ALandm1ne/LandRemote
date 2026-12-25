package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
)

type outbound struct {
	id      uint64
	replies chan []byte
	cancel  context.CancelCauseFunc
}

type Sender struct {
	progress
	t      Transport
	low    chan struct{}
	mu     sync.Mutex
	active *outbound
}

func NewSender(t Transport) *Sender {
	s := &Sender{t: t, low: make(chan struct{}, 1)}
	t.OnBufferedAmountLow(DefaultLowWaterBytes, func() {
		select {
		case s.low <- struct{}{}:
		default:
		}
	})
	return s
}

// Handle consumes responses, including peer cancellation, concurrently with Send.
func (s *Sender) Handle(b []byte) error {
	k, id, e := Inspect(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active
	if e != nil {
		if a != nil {
			a.cancel(e)
		}
		return e
	}
	if a == nil || a.id != id {
		return errors.New("no matching outgoing transfer")
	}
	switch k {
	case Rejected:
		var v Reject
		e = decodeControl(b, id, &v, &v.TransferID)
		if e == nil {
			a.cancel(remoteError(v.Reason))
			return nil
		}
	case Cancelled:
		var v Cancel
		e = decodeControl(b, id, &v, &v.TransferID)
		if e == nil {
			a.cancel(remoteError(v.Reason))
			return nil
		}
	case Accepted, Ack, Completed:
		select {
		case a.replies <- append([]byte(nil), b...):
			return nil
		default:
			e = errors.New("too many transfer replies")
		}
	default:
		e = malformed
	}
	a.cancel(e)
	return e
}

func (s *Sender) Cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		s.active.cancel(context.Canceled)
	}
}

func (s *Sender) send(ctx context.Context, b []byte) error {
	if s.t.BufferedAmount() >= DefaultHighWaterBytes {
		for s.t.BufferedAmount() > DefaultLowWaterBytes {
			select {
			case <-s.low:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return s.t.Send(b)
}

func (a *outbound) reply(ctx context.Context, want FrameType, v any, id *uint64) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case b := <-a.replies:
		if FrameType(b[1]) != want {
			return malformed
		}
		return decodeControl(b, a.id, v, id)
	}
}

// Send owns and closes each opened reader. Open must honor ctx if it can block,
// and a blocking reader must support concurrent Close to interrupt Read.
// Use a fresh nonzero transfer ID across both directions of a session.
func (s *Sender) Send(parent context.Context, o Offer, open func(context.Context, OfferFile) (io.ReadCloser, error)) (err error) {
	pages, e := offerFrames(o)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	a := &outbound{o.TransferID, make(chan []byte, 4), cancel}
	s.mu.Lock()
	if s.active != nil {
		s.mu.Unlock()
		return errors.New("sender busy")
	}
	s.active = a
	s.mu.Unlock()
	s.start(o, "send")
	defer func() {
		if err != nil {
			s.fail(err)
			_ = sendControl(s.t, Cancelled, a.id, Cancel{a.id, "sender stopped"})
		}
		s.mu.Lock()
		s.active = nil
		s.mu.Unlock()
	}()
	for _, b := range pages {
		if e = s.send(ctx, b); e != nil {
			return e
		}
	}
	var ok Accept
	if e = a.reply(ctx, Accepted, &ok, &ok.TransferID); e != nil {
		return e
	}
	for _, f := range o.Files {
		s.change(func(p *Progress) {
			p.State = "sending"
			p.CurrentFile = f.Name
		})
		r, e := open(ctx, f)
		if e != nil {
			return e
		}
		closeReader := sync.OnceValue(r.Close)
		stopClosing := context.AfterFunc(ctx, func() { closeReader() })
		done, e := s.sendFile(ctx, a.id, f, r)
		stopClosing()
		if e = errors.Join(context.Cause(ctx), e, closeReader()); e != nil {
			return e
		}
		b, e := encodeControl(Done, a.id, done)
		if e != nil {
			return e
		}
		if e = s.send(ctx, b); e != nil {
			return e
		}
		var ack FileAck
		if e = a.reply(ctx, Ack, &ack, &ack.TransferID); e != nil {
			return e
		}
		if ack.FileID != f.FileID || !ack.OK {
			return fmt.Errorf("file acknowledgement failed: %s", ack.Error)
		}
		s.change(func(p *Progress) { p.FilesDone++ })
	}
	var end Complete
	if e = a.reply(ctx, Completed, &end, &end.TransferID); e != nil {
		return e
	}
	if !end.OK {
		return remoteError(end.Error)
	}
	s.change(func(p *Progress) {
		p.State = "complete"
		p.CurrentFile = ""
	})
	return nil
}

func (s *Sender) sendFile(ctx context.Context, id uint64, f OfferFile, r io.Reader) (FileDone, error) {
	done := FileDone{TransferID: id, FileID: f.FileID, Size: f.Size}
	h := sha256.New()
	p := make([]byte, ChunkPayloadSize)
	var off int64
	for off < f.Size {
		if err := context.Cause(ctx); err != nil {
			return done, err
		}
		n, e := io.ReadFull(r, p[:min(int64(len(p)), f.Size-off)])
		if e != nil {
			return done, e
		}
		if e = s.send(ctx, chunk(id, f.FileID, off, p[:n])); e != nil {
			return done, e
		}
		h.Write(p[:n])
		off += int64(n)
		s.change(func(v *Progress) { v.BytesTransferred += int64(n) })
	}
	if _, e := io.ReadFull(r, p[:1]); e != io.EOF {
		return done, errors.New("source changed length or failed at EOF")
	}
	done.SHA256 = hex.EncodeToString(h.Sum(nil))
	return done, nil
}
