package controller

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sync/atomic"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

const (
	transferIdle             = 2 * time.Minute
	transferPreparationLimit = 30 * time.Minute
)

// Each stream is a single attempt. Only the disk worker calls Send or
// receiver.Handle. Pion routes replies and credit without waiting for disk.
type transferStream struct {
	files *transferControl
	task  *transferTask
	ctx   context.Context
	stop  context.CancelCauseFunc
	idle  *time.Timer

	sender         *transfer.ResumableSender
	sent, consumed atomic.Uint64
	wake           chan struct{}

	receiver      *transfer.ResumableReceiver
	frames        chan []byte
	attempt       string
	ack           atomic.Bool
	started       time.Time
	hashed, total int64 // guarded by files.mu
	receiving     bool  // once the query is accepted, ignore preparation reports
}

func newTransferStream(t *transferControl, task *transferTask) *transferStream {
	ctx, stop := context.WithCancelCause(t.ctx)
	a := &transferStream{files: t, task: task, ctx: ctx, stop: stop, started: time.Now()}
	a.idle = time.AfterFunc(transferIdle, func() { stop(context.DeadlineExceeded) })
	if task.info.Direction == "upload" {
		a.wake = make(chan struct{}, 1)
		a.sender = transfer.NewResumableSender(a)
	} else {
		a.frames = make(chan []byte, transfer.DiskWindowChunks+8)
		if t.prepare {
			a.attempt, _ = rendezvous.RandomHex(16)
		}
	}
	return a
}

func (a *transferStream) progress(info *transferInfo) {
	var p transfer.Progress
	if a.sender != nil {
		p = (*transfer.Sender)(a.sender).Snapshot()
	} else if a.receiver != nil {
		p = a.receiver.Snapshot()
	}
	info.TotalBytes, info.DoneBytes = max(p.BytesTotal, a.total), p.BytesTransferred
}

func (a *transferStream) finish(result transfer.ResumeResult, err error) {
	a.idle.Stop()
	info := &a.task.info
	a.progress(info)
	cause := context.Cause(a.ctx)
	switch {
	case err == nil:
		if a.sender != nil {
			info.RemotePath = result.RelativePath
		} else {
			info.LocalPath = filepath.Join(filepath.Dir(info.LocalPath), result.RelativePath)
		}
		if result.Skipped {
			info.State = "skipped"
		} else {
			info.State, info.DoneBytes = "completed", info.TotalBytes
		}
	case errors.Is(cause, errTransferCanceled):
		info.State = "canceled"
	case errors.Is(cause, context.DeadlineExceeded):
		info.State, info.Error = "failed", "transfer_timeout"
	case errors.Is(cause, transfer.ErrPermissionDenied), a.files.ctx.Err() != nil:
		info.State, info.Error = "failed", "transfer_unavailable"
	default:
		// Neither the native bridge nor the host gets an OS diagnostic.
		info.State, info.Error = "failed", "transfer_failed"
	}
}

func (a *transferStream) BufferedAmount() uint64 { return a.files.dc.BufferedAmount() }

func (a *transferStream) OnBufferedAmountLow(n uint64, notify func()) {
	a.files.dc.SetBufferedAmountLowThreshold(n)
	a.files.dc.OnBufferedAmountLow(notify)
}

func (a *transferStream) credit(n uint64) {
	if n > a.sent.Load() || n <= a.consumed.Load() {
		return
	}
	a.consumed.Store(n)
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *transferStream) Send(b []byte) error {
	k, id, err := transfer.InspectV2(b)
	if err != nil || id != a.task.wireID {
		return transfer.ErrInvalidRequest
	}
	if k == transfer.ResumeChunkFrame {
		for a.sent.Load() >= a.consumed.Load()+transfer.DiskWindowChunks {
			select {
			case <-a.ctx.Done():
				return context.Cause(a.ctx)
			case <-a.wake:
			}
		}
		a.sent.Add(1)
	}
	if a.files.ctx.Err() != nil || !a.files.bound() {
		return transfer.ErrPermissionDenied
	}
	switch k {
	case transfer.ResumeCancelFrame, transfer.ResumePauseFrame, transfer.ResumeRejectFrame:
		// Terminal messages must outlive the canceled task context.
	default:
		if err := context.Cause(a.ctx); err != nil {
			return err
		}
	}
	a.idle.Reset(transferIdle)
	return a.files.dc.Send(b)
}

func (a *transferStream) receive(k transfer.FrameType, b []byte) {
	if a.sender != nil {
		switch k {
		case transfer.ResumeOfferFrame, transfer.ResumeAcceptFrame, transfer.ResumeResultFrame:
			if err := a.sender.Handle(b); err != nil {
				a.stop(err)
			}
		case transfer.ResumePauseFrame, transfer.ResumeCancelFrame, transfer.ResumeRejectFrame:
			_ = a.sender.Handle(b)
			a.stop(transfer.ErrPaused) // release any concurrent disk credit wait
		}
		return
	}
	if !a.ack.Load() {
		return
	}
	select {
	case a.frames <- b:
	default:
		a.stop(transfer.ErrLimitExceeded)
	}
}

// An attempt ACK separates old binary frames from a retry using the same
// checkpoint ID. Progress extends the idle limit only while hashing advances.
func (a *transferStream) preparation(c transfer.ControlV2) {
	if a.attempt == "" || c.Attempt != a.attempt || a.task.wireID != c.TransferID || a.ctx.Err() != nil || a.receiving {
		return
	}
	left := transferPreparationLimit - time.Since(a.started)
	if left <= 0 {
		a.stop(context.DeadlineExceeded)
		return
	}
	if c.Op == "prepare_ack_v1" {
		if c.Cancel {
			a.stop(transfer.ErrInvalidRequest)
		} else {
			a.ack.Store(true)
		}
		return
	}
	if a.ack.Load() && c.Hashed > a.hashed && c.Hashed <= c.Total && (a.hashed == 0 || a.total == c.Total) {
		a.hashed, a.total = c.Hashed, c.Total
		a.idle.Reset(min(transferIdle, left))
	}
}

func (a *transferStream) execute() (transfer.ResumeResult, error) {
	if a.sender == nil {
		return a.download()
	}
	var empty transfer.ResumeResult
	info := a.task.info
	stat, err := os.Stat(info.LocalPath)
	if err != nil || !stat.Mode().IsRegular() {
		return empty, transfer.ErrInvalidName
	}
	f, err := os.Open(info.LocalPath)
	if err != nil {
		return empty, err
	}
	defer f.Close()
	interrupt := context.AfterFunc(a.ctx, func() { _ = f.Close() })
	defer interrupt()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(stat, opened) {
		return empty, transfer.ErrInvalidName
	}
	q := transfer.ResumeQuery{TransferID: a.task.wireID, FileID: 1, RelativePath: info.RemotePath, TotalSize: opened.Size(), ConflictPolicy: a.task.policy}
	result, err := a.sender.SendWithPreparation(a.ctx, q, f, func(int64) { a.idle.Reset(transferIdle) })
	if err != nil && errors.Is(context.Cause(a.ctx), errTransferCanceled) {
		// During the prehash the sender has not yet emitted a query. A
		// previous attempt can still have a checkpoint on the host.
		_ = a.Send(transfer.CancelFrameV2(q.TransferID))
	}
	return result, err
}

func (a *transferStream) download() (transfer.ResumeResult, error) {
	var empty transfer.ResumeResult
	info := a.task.info
	store, err := transfer.NewDownloadCheckpointStore(a.ctx, info.LocalPath)
	if err != nil {
		return empty, err
	}
	defer store.Close()
	r := transfer.NewResumableReceiver(a, store, func(q transfer.ResumeQuery) error {
		a.files.mu.Lock()
		defer a.files.mu.Unlock()
		if a.ctx.Err() != nil || a.receiving || q.TransferID != a.task.wireID || q.FileID != 1 ||
			q.RelativePath != path.Base(info.RemotePath) || q.ConflictPolicy != a.task.policy || q.FinalSHA256 == "" ||
			a.hashed != 0 && a.total != q.TotalSize {
			return transfer.ErrPermissionDenied
		}
		a.receiving = true
		return nil
	})
	a.files.mu.Lock()
	a.receiver = r
	a.files.mu.Unlock()
	if a.attempt == "" {
		a.ack.Store(true)
	}
	pull := transfer.ControlV2{Op: "pull", TransferID: a.task.wireID, RemotePath: info.RemotePath, ConflictPolicy: a.task.policy, Attempt: a.attempt}
	if a.ctx.Err() != nil || a.files.control(pull) != nil {
		return empty, transfer.ErrInvalidRequest
	}
	defer func() {
		if r.Result().RelativePath != "" {
			return
		}
		cancel := errors.Is(context.Cause(a.ctx), errTransferCanceled)
		_ = a.files.control(transfer.ControlV2{Op: "pull_stop", TransferID: pull.TransferID, Attempt: a.attempt, Cancel: cancel})
		if cancel {
			_ = r.Cancel()
			// A resumed download may be canceled before its new query or
			// during verification, after Handle has released the partial.
			_ = store.Discard(transfer.ResumeQuery{TransferID: pull.TransferID, FileID: 1,
				RelativePath: path.Base(info.RemotePath), ConflictPolicy: a.task.policy})
		} else {
			_ = r.Disconnect()
		}
	}()
	var chunks uint64
	for {
		select {
		case <-a.ctx.Done():
			return empty, context.Cause(a.ctx)
		case b := <-a.frames:
			if a.ctx.Err() != nil {
				return empty, context.Cause(a.ctx)
			}
			a.idle.Reset(transferIdle)
			k := transfer.FrameType(b[1]) // already checked by InspectV2
			switch k {
			case transfer.ResumePauseFrame, transfer.ResumeRejectFrame, transfer.ResumeCancelFrame:
				return empty, transfer.ErrPaused
			}
			err := r.Handle(b)
			if result := r.Result(); result.RelativePath != "" {
				return result, nil
			}
			if err != nil {
				return empty, err
			}
			if k == transfer.ResumeChunkFrame {
				chunks++
				if chunks%(transfer.DiskWindowChunks/2) == 0 {
					if err := a.files.control(transfer.ControlV2{Op: "credit", ID: pull.TransferID, Chunks: chunks}); err != nil {
						return empty, err
					}
				}
			}
		}
	}
}
