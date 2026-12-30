package winclipboard

import (
	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
)

type InstallOutcome uint8

const (
	InstallSuppressed InstallOutcome = iota + 1
	InstallUnchanged
	InstallPublished
	InstallPartial
	InstallReplaced
	InstallUnknown
)

type InstallResult struct {
	PublishEpoch             uint64
	Outcome                  InstallOutcome
	Sequence, HRESULT, Win32 uint32
	OwnerCurrent             bool
}

// publicationMu orders native installations and listener observations. The
// watcher lock is released while the STA is running so suspend/close can
// invalidate a queued or in-flight transaction immediately.
func (w *Watcher) beginPublication(id clipboardwire.Ref) (InstallResult, func(bool)) {
	w.publicationEpoch++
	result := InstallResult{PublishEpoch: w.publicationEpoch, Outcome: InstallUnchanged}
	diag.Record(diag.Event{Stage: diag.PublicationQueued, PublishRev: result.PublishEpoch, Operation: id.UpdateID, GrantRev: id.Generation})
	previous := w.localFiles
	if previous != nil {
		previous.mu.Lock()
		previous.hold = make(chan struct{})
		previous.mu.Unlock()
	}
	return result, func(changed bool) {
		if previous != nil {
			if changed && w.localFiles == previous {
				w.retireLocalFiles()
			}
			previous.mu.Lock()
			close(previous.hold)
			previous.hold = nil
			previous.mu.Unlock()
		}
		if changed {
			w.retirePublished()
			w.pending = nil
			w.dropSnapshot()
		}
	}
}

func (w *Watcher) retirePublished() {
	if w.publishedManager != nil {
		w.publishedManager.RevokeRemote(w.publishedID)
		w.echo.ReleaseOffer(w.publishedID)
		w.publishedManager = nil
		w.publishedID = clipboardwire.Ref{}
	}
}

func (w *Watcher) InstallRemoteFilesResult(m *DelayedFileOfferManager, id clipboardwire.Ref, expected uint32) (InstallResult, error) {
	w.publicationMu.Lock()
	defer w.publicationMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	unchanged := InstallResult{Outcome: InstallUnchanged}
	if !w.gate() || !w.permit(clipboardwire.KindFileList) || !w.permit(clipboardwire.KindText) {
		return unchanged, ErrPaused
	}
	if !w.opts.LazyFiles || w.installFiles == nil || m == nil {
		return unchanged, ErrUnsupported
	}
	if id.Origin == w.opts.originID() || w.echo.SuppressOffer(id) {
		return InstallResult{Outcome: InstallSuppressed}, nil
	}
	if expected == 0 || w.ops.sequence() != expected {
		return unchanged, ErrNoUpdate
	}
	lease, err := m.lease(id)
	if err != nil {
		return unchanged, err
	}
	txn, finish := w.beginPublication(id)
	generation := w.transition.Load()
	w.mu.Unlock()
	result, err := w.installFiles(m, id, expected, txn.PublishEpoch, generation)
	w.mu.Lock()
	if err == nil && (lease.Err() != nil || generation != w.transition.Load() || !w.allowed() || !w.permit(clipboardwire.KindFileList) || !w.permit(clipboardwire.KindText)) {
		result.Outcome = InstallPartial
		err = ErrPaused
	}
	if err == nil && (result.Sequence == 0 || !result.OwnerCurrent || w.ownsFiles != nil && !w.ownsFiles()) {
		result.Outcome = InstallReplaced
		err = ErrNoUpdate
	}
	finish(result.Outcome != InstallUnchanged)
	if err != nil {
		m.RevokeRemote(id)
		return result, err
	}
	w.publishedManager, w.publishedID = m, id
	w.lastSeq = result.Sequence
	w.echo.RecordOffer(id, result.Sequence)
	diag.Record(diag.Event{Stage: diag.PublicationCommitted, PublishRev: result.PublishEpoch, Operation: id.UpdateID, GrantRev: id.Generation})
	return result, nil
}
