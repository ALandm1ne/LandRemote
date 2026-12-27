package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"path"
)

// ResumableSender reuses the v1 transport watermarks and concurrent reply
// queue. It has a separate parser, state machine and cancellation semantics.
type ResumableSender Sender

func NewResumableSender(t Transport) *ResumableSender {
	return (*ResumableSender)(NewSender(t))
}

var (
	errExplicitCancel = errors.New("sender cancelled transfer")
	errPeerCancel     = errors.New("receiver cancelled transfer")
	errPeerPause      = errors.New("receiver paused transfer")
	errPeerReject     = remoteError("rejected")
)

func (s *ResumableSender) stop(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		s.active.cancel(cause)
	}
}

func (s *ResumableSender) Cancel() { s.stop(errExplicitCancel) }
func (s *ResumableSender) Pause()  { s.stop(ErrPaused) }

// Handle may run on the transport reader concurrently with Send.
func (s *ResumableSender) Handle(b []byte) error {
	k, id, err := InspectV2(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active
	if err != nil {
		if a != nil {
			a.cancel(err)
		}
		return err
	}
	if a == nil || id != a.id {
		return errors.New("no matching resumable transfer")
	}
	switch k {
	case ResumeRejectFrame:
		a.cancel(errPeerReject)
	case ResumeCancelFrame:
		a.cancel(errPeerCancel)
	case ResumePauseFrame:
		a.cancel(errPeerPause)
	case ResumeOfferFrame, ResumeAcceptFrame, ResumeResultFrame:
		select {
		case a.replies <- append([]byte(nil), b...):
			return nil
		default:
			err = malformed
		}
	default:
		err = malformed
	}
	if err != nil {
		a.cancel(err)
	}
	return err
}

func (a *outbound) exchange(ctx context.Context, s *ResumableSender, k FrameType, v any, want FrameType, reply any) error {
	b, err := encodeV2(k, a.id, v)
	if err != nil {
		return err
	}
	if err := (*Sender)(s).send(ctx, b); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case b := <-a.replies:
		if FrameType(b[1]) != want {
			return malformed
		}
		return decodeV2(b, reply)
	}
}

// Send transfers a single seekable source. The caller owns src and must
// interrupt any blocking Read/Seek on cancellation. Supply a trusted digest
// to avoid a fingerprint pass. Otherwise a full prehash detects even a
// same-length edit after the checkpoint. Context loss preserves the partial.
// Only an explicit Cancel requests its deletion.
func (s *ResumableSender) Send(parent context.Context, q ResumeQuery, src io.ReadSeeker) (ResumeResult, error) {
	return s.SendWithPreparation(parent, q, src, nil)
}

// SendWithPreparation reports cumulative source bytes read for the initial
// fingerprint only. The callback runs on the reader and must not block.
func (s *ResumableSender) SendWithPreparation(parent context.Context, q ResumeQuery, src io.ReadSeeker, report func(int64)) (result ResumeResult, err error) {
	if err := q.normalize(); err != nil {
		return result, err
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	a := &outbound{q.TransferID, make(chan []byte, 1), cancel}
	s.mu.Lock()
	if s.active != nil {
		s.mu.Unlock()
		return result, errors.New("sender busy")
	}
	s.active = a
	s.mu.Unlock()
	s.startResume(q, "send")
	notify := false
	defer func() {
		if err != nil {
			k := ResumePauseFrame
			switch context.Cause(ctx) {
			case errExplicitCancel, errPeerCancel:
				k, err = ResumeCancelFrame, context.Canceled
				notify = notify && context.Cause(ctx) != errPeerCancel
				s.stopResume(k)
			case ErrPaused, errPeerPause:
				notify = notify && context.Cause(ctx) != errPeerPause
				err = ErrPaused
				s.stopResume(k)
			case errPeerReject:
				notify = false
				s.fail(err)
			default:
				s.fail(err)
			}
			if notify {
				b, _ := encodeV2(k, a.id, nil)
				err = errors.Join(err, s.t.Send(b))
			}
		} else {
			s.completeResume()
		}
		s.mu.Lock()
		s.active = nil
		s.mu.Unlock()
	}()

	if q.FinalSHA256 == "" {
		h := sha256.New()
		firstPass := src
		if report != nil {
			firstPass = &prehashReader{ReadSeeker: src, report: report}
		}
		if err := readPrefix(ctx, firstPass, h, q.TotalSize); err != nil {
			return result, err
		}
		if err := checkSourceEOF(src); err != nil {
			return result, err
		}
		q.FinalSHA256 = hex.EncodeToString(h.Sum(nil))
	}
	var offer ResumeOffer
	notify = true
	if err := a.exchange(ctx, s, ResumeQueryFrame, q, ResumeOfferFrame, &offer); err != nil {
		return result, err
	}
	if offer.FileID != q.FileID || offer.ReceivedBytes < 0 || offer.ReceivedBytes > q.TotalSize {
		return result, malformed
	}
	if offer.Skipped {
		if q.ConflictPolicy != ConflictSkip || offer.ReceivedBytes != 0 {
			return result, malformed
		}
		return ResumeResult{FileID: q.FileID, RelativePath: q.RelativePath, Skipped: true}, nil
	}

	h := sha256.New()
	if err := readPrefix(ctx, src, h, offer.ReceivedBytes); err != nil {
		return result, err
	}
	proof := ResumeProof{q.FileID, offer.ReceivedBytes, hex.EncodeToString(h.Sum(nil))}
	var accept ResumeAccept
	if err := a.exchange(ctx, s, ResumeProofFrame, proof, ResumeAcceptFrame, &accept); err != nil {
		return result, err
	}
	off := accept.ResumeOffset
	if accept.FileID != q.FileID || off != 0 && off != offer.ReceivedBytes {
		return result, malformed
	}
	if off != offer.ReceivedBytes {
		if err := readPrefix(ctx, src, h, 0); err != nil {
			return result, err
		}
	}
	s.change(func(p *Progress) { p.State, p.BytesTransferred = "sending", off })
	buf := make([]byte, ChunkPayloadSize)
	for off < q.TotalSize {
		if err := context.Cause(ctx); err != nil {
			return result, err
		}
		n, err := io.ReadFull(src, buf[:min(int64(len(buf)), q.TotalSize-off)])
		if err != nil {
			return result, err
		}
		c := ResumeChunk{q.FileID, off, buf[:n]}
		h.Write(c.Data)
		if err := (*Sender)(s).send(ctx, c.encode(a.id)); err != nil {
			return result, err
		}
		off += int64(n)
		s.change(func(p *Progress) { p.BytesTransferred = off })
	}
	if err := checkSourceEOF(src); err != nil {
		return result, err
	}
	if hex.EncodeToString(h.Sum(nil)) != q.FinalSHA256 {
		return result, errors.New("source fingerprint changed during transfer")
	}
	done := FileDone{q.TransferID, q.FileID, q.TotalSize, q.FinalSHA256}
	if err := a.exchange(ctx, s, ResumeDoneFrame, done, ResumeResultFrame, &result); err != nil {
		return ResumeResult{}, err
	}
	resolved, err := ParseManagerPath(result.RelativePath, false)
	if err != nil || result.FileID != q.FileID || result.ResumeOffset != accept.ResumeOffset ||
		path.Dir(resolved.String()) != path.Dir(q.RelativePath) ||
		result.Renamed != (resolved.String() != q.RelativePath) ||
		result.Renamed && q.ConflictPolicy != ConflictRename || result.Skipped && q.ConflictPolicy != ConflictSkip {
		return ResumeResult{}, malformed
	}
	return result, nil
}

type prehashReader struct {
	io.ReadSeeker
	report func(int64)
	read   int64
}

func (r *prehashReader) Read(buf []byte) (int, error) {
	n, err := r.ReadSeeker.Read(buf)
	if n > 0 && (err == nil || err == io.EOF) {
		r.read += int64(n)
		r.report(r.read)
	}
	return n, err
}

func readPrefix(ctx context.Context, src io.ReadSeeker, h hash.Hash, n int64) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h.Reset()
	buf := make([]byte, 64*1024)
	for n > 0 {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		read, err := io.ReadFull(src, buf[:min(n, int64(len(buf)))])
		if err != nil {
			return err
		}
		h.Write(buf[:read])
		n -= int64(read)
	}
	return nil
}

func checkSourceEOF(src io.Reader) error {
	if _, err := io.ReadFull(src, make([]byte, 1)); err != io.EOF {
		return errors.New("source changed length or failed at EOF")
	}
	return nil
}
