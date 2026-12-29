package transfer

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
)

var ErrPaused = errors.New("transfer paused")

func (s *progress) startResume(q ResumeQuery, direction string) {
	s.change(func(p *Progress) {
		*p = Progress{TransferID: q.TransferID, Direction: direction, State: "offered", FilesTotal: 1,
			BytesTotal: q.TotalSize, CurrentFile: q.RelativePath}
	})
}

func (s *progress) completeResume() {
	s.change(func(p *Progress) {
		p.State, p.FilesDone, p.CurrentFile = "complete", 1, ""
	})
}

func (s *progress) stopResume(k FrameType) {
	s.change(func(p *Progress) {
		if k == ResumeCancelFrame {
			p.State = "cancelled"
		} else {
			p.State = "paused"
		}
	})
}

// ResumableReceiver handles one ordered stream. Approval runs for every
// attempt (including retries) before filesystem access. It must authorize
// the relative path and policy, including any requested overwrite.
// As with Receiver, callbacks must not reenter this receiver synchronously.
type ResumableReceiver struct {
	progress
	mu       sync.Mutex
	t        Transport
	store    *CheckpointStore
	approve  func(ResumeQuery) error
	current  *partial
	accepted bool
	start    int64
	result   ResumeResult
}

func NewResumableReceiver(t Transport, store *CheckpointStore, approve func(ResumeQuery) error) *ResumableReceiver {
	return &ResumableReceiver{t: t, store: store, approve: approve}
}

// Result reports the locally resolved name even if the final reply was lost.
// A nonempty RelativePath means publication or an explicit skip succeeded.
func (r *ResumableReceiver) Result() ResumeResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result
}

func (r *ResumableReceiver) reply(k FrameType, id uint64, v any) error {
	b, err := encodeV2(k, id, v)
	if err != nil {
		return err
	}
	return r.t.Send(b)
}

func (r *ResumableReceiver) release(discard bool) error {
	p := r.current
	if p == nil {
		return nil
	}
	r.current, r.accepted, r.start = nil, false, 0
	var err error
	if discard {
		err = p.discard()
	} else if p.file != nil && p.offset != p.saved {
		err = p.checkpoint()
	}
	return errors.Join(err, p.close())
}

func (r *ResumableReceiver) stop(k FrameType, notify bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return nil
	}
	id := r.current.q.TransferID
	r.stopResume(k)
	err := r.release(k == ResumeCancelFrame)
	if notify {
		err = errors.Join(err, r.reply(k, id, nil))
	}
	return err
}

// Disconnect flushes the latest prefix without attempting a reply.
func (r *ResumableReceiver) Disconnect() error { return r.stop(ResumePauseFrame, false) }
func (r *ResumableReceiver) Pause() error      { return r.stop(ResumePauseFrame, true) }
func (r *ResumableReceiver) Cancel() error     { return r.stop(ResumeCancelFrame, true) }

func (r *ResumableReceiver) Handle(b []byte) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, id, err := InspectV2(b)
	if err != nil {
		if r.current != nil {
			id = r.current.q.TransferID
			r.fail(err)
			return errors.Join(err, r.release(false), r.reply(ResumeRejectFrame, id, nil))
		}
		return err
	}
	p := r.current
	if p != nil && p.q.TransferID != id {
		if k == ResumeQueryFrame {
			return r.reply(ResumeRejectFrame, id, nil)
		}
		return malformed
	}
	if k == ResumePauseFrame || k == ResumeCancelFrame {
		if p != nil {
			r.stopResume(k)
		}
		return r.release(k == ResumeCancelFrame)
	}
	committed := false
	defer func() {
		if err != nil && !committed {
			r.fail(err)
			// Preserve the last valid prefix on protocol or transport failure.
			// Never send a local error or path back to the peer.
			err = errors.Join(err, r.release(false), r.reply(ResumeRejectFrame, id, nil))
		}
	}()
	if p == nil {
		if k != ResumeQueryFrame {
			return malformed
		}
		return r.query(id, b)
	}
	if !r.accepted {
		var proof ResumeProof
		if k != ResumeProofFrame || decodeV2(b, &proof) != nil || proof.FileID != p.q.FileID ||
			proof.ReceivedBytes != p.offset || !validDigest(proof.PrefixSHA256) {
			return malformed
		}
		if !strings.EqualFold(proof.PrefixSHA256, p.sum()) {
			if err := p.reset(); err != nil {
				return err
			}
		}
		r.accepted, r.start = true, p.offset
		r.change(func(v *Progress) { v.State, v.BytesTransferred = "receiving", p.offset })
		return r.reply(ResumeAcceptFrame, id, ResumeAccept{p.q.FileID, p.offset})
	}
	switch k {
	case ResumeChunkFrame:
		if err := p.write(decodeResumeChunk(b)); err != nil {
			return err
		}
		r.change(func(v *Progress) { v.BytesTransferred = p.offset })
		return nil
	case ResumeDoneFrame:
		var done FileDone
		if decodeV2(b, &done) != nil || done.TransferID != id || done.FileID != p.q.FileID ||
			done.Size != p.q.TotalSize || !validDigest(done.SHA256) {
			return malformed
		}
		result, err := p.commit(strings.ToLower(done.SHA256), r.start)
		if result.RelativePath == "" {
			return err
		}
		// A lost acknowledgement cannot roll back a published file.
		committed = true
		r.result = result
		if r.store.downloadName != "" {
			// A pull authorizes a wire basename only. Never send the app's
			// private name (including any conflict suffix) to the host.
			result.RelativePath, result.Renamed = p.q.RelativePath, false
		}
		r.completeResume()
		return errors.Join(err, r.release(false), r.reply(ResumeResultFrame, id, result))
	}
	return malformed
}

func (r *ResumableReceiver) query(id uint64, b []byte) error {
	r.result = ResumeResult{}
	var q ResumeQuery
	if decodeV2(b, &q) != nil || q.TransferID != id || q.normalize() != nil {
		return malformed
	}
	r.startResume(q, "receive")
	if r.approve == nil {
		return ErrPermissionDenied
	}
	if err := r.approve(q); err != nil {
		return err
	}
	p, err := r.store.begin(q)
	if err != nil {
		return err
	}
	r.current = p
	if q.ConflictPolicy == ConflictSkip {
		exists, err := p.dir.exists(filepath.Base(p.rel))
		if err != nil {
			return err
		}
		if exists {
			if err := r.release(true); err != nil {
				return err
			}
			r.result = ResumeResult{FileID: q.FileID, RelativePath: q.RelativePath, Skipped: true}
			if r.store.downloadName != "" {
				r.result.RelativePath = r.store.downloadName
			}
			r.completeResume()
			return r.reply(ResumeOfferFrame, id, ResumeOffer{FileID: q.FileID, Skipped: true})
		}
	}
	if err := p.restore(); err != nil {
		return err
	}
	return r.reply(ResumeOfferFrame, id, ResumeOffer{FileID: q.FileID, ReceivedBytes: p.offset})
}
