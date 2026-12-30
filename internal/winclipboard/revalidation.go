package winclipboard

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
)

type SourceGate interface {
	EnumerationAlive() bool
	ValidatePublication(context.Context) error
	ValidateRead(context.Context) error
}

type FileValidity uint8

const (
	FilePending FileValidity = iota
	FileValid
	FileRevoked
)

const recheckBudget = 300 * time.Millisecond

type fileClipboard interface {
	readHDROP(owner uintptr, allowed func() bool) (Content, uint32, error)
}

type fileCopyIdentity struct {
	mu          sync.Mutex
	watcher     *Watcher
	generation  uint64
	seq         uint32 // zero is terminal, never a temporary observation
	owner       uintptr
	paths       []string
	sameSource  func(func() bool) bool
	verifyRoots func(func() bool) error
	hold        chan struct{}
	checking    chan struct{}
	deadline    time.Time
	unverified  bool // paths matched during enumeration, verify snapshot before publication
	cause       clipboardwire.RevokeReason
	invalidated bool // guarded by watcher.mu
}

type FileIdentityState struct {
	CopyGeneration  uint64
	Sequence        uint32
	Deadline        time.Time
	Validity        FileValidity
	Cause           clipboardwire.RevokeReason
	Bound, Checking bool
}

func (c Content) FileIdentity() FileIdentityState {
	id := c.identity
	if id == nil {
		return FileIdentityState{Validity: FileRevoked}
	}
	id.mu.Lock()
	defer id.mu.Unlock()
	status := FilePending
	if id.seq == 0 {
		status = FileRevoked
	} else if id.checking == nil && id.sameSource != nil && !id.unverified {
		status = FileValid
	}
	return FileIdentityState{id.generation, id.seq, id.deadline, status, id.cause, id.sameSource != nil, id.checking != nil}
}

func (id *fileCopyIdentity) log(stage uint16, cause clipboardwire.RevokeReason) {
	diag.Record(diag.Event{Stage: stage, Operation: id.generation, Cause: uint16(cause)})
}

func (id *fileCopyIdentity) allowed() bool {
	w := id.watcher
	return !w.closing.Load() && !w.paused.Load() && w.opts.Allowed() && w.permit(clipboardwire.KindFileList) && w.permit(clipboardwire.KindText)
}

func (id *fileCopyIdentity) EnumerationAlive() bool {
	id.mu.Lock()
	alive := id.seq != 0
	id.mu.Unlock()
	return alive && id.allowed()
}

// Existing callers pass FileCurrent back to LocalFileOffer. While enumerating
// it must never wait on the snapshot it is itself building.
func (id *fileCopyIdentity) compatibleGate() bool {
	id.mu.Lock()
	bound := id.sameSource != nil
	id.mu.Unlock()
	if !bound {
		return id.EnumerationAlive()
	}
	return id.current(id.watcher) != 0
}

func (id *fileCopyIdentity) ValidatePublication(ctx context.Context) error {
	id.mu.Lock()
	bound := id.sameSource != nil
	id.mu.Unlock()
	if !bound {
		return clipboardwire.ErrFileBusy
	}
	_, err := id.validate(ctx)
	return err
}

func (id *fileCopyIdentity) ValidateRead(ctx context.Context) error {
	return id.ValidatePublication(ctx)
}

func (id *fileCopyIdentity) current(w *Watcher) uint32 {
	seq, _ := id.validate(context.Background())
	return seq
}

func (id *fileCopyIdentity) retire(w *Watcher, cause clipboardwire.RevokeReason) {
	id.retireIf(w, cause, nil)
}
func (id *fileCopyIdentity) retireIf(w *Watcher, cause clipboardwire.RevokeReason, ready chan struct{}) {
	id.mu.Lock()
	if id.seq == 0 || ready != nil && id.checking != ready {
		id.mu.Unlock()
		return
	}
	id.seq, id.cause = 0, cause
	pending := id.checking
	id.checking = nil
	id.mu.Unlock()
	if ready != nil {
		id.log(diag.SourceRecheckTimeout, cause)
	}
	id.log(diag.SourceRevoked, cause)
	if w != nil {
		w.mu.Lock()
		id.invalidateLocked(w)
		w.mu.Unlock()
	}
	if pending != nil {
		close(pending)
	}
}

// InvalidateFiles is the legacy whole-session callback. A late worker
// must never run it against the next generation.
func (id *fileCopyIdentity) invalidateLocked(w *Watcher) {
	if w.localFiles == id && !id.invalidated && w.opts.InvalidateFiles != nil {
		id.invalidated = true
		w.opts.InvalidateFiles()
	}
}

func (id *fileCopyIdentity) validate(ctx context.Context) (uint32, error) {
	w := id.watcher
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !id.allowed() {
			id.retire(w, clipboardwire.RevokePolicy)
			return 0, ErrPaused
		}
		seq := w.ops.sequence()
		id.mu.Lock()
		if id.seq == 0 {
			id.mu.Unlock()
			return 0, clipboardwire.ErrFileStale
		}
		if hold := id.hold; hold != nil {
			id.mu.Unlock()
			select {
			case <-hold:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		if id.checking == nil && id.seq == seq && (!id.unverified || id.sameSource == nil) {
			id.mu.Unlock()
			return seq, nil
		}
		if id.checking == nil {
			id.checking = make(chan struct{})
			id.deadline = time.Now().Add(recheckBudget)
			id.log(diag.SourceSequenceChanged, 0)
			ready := id.checking
			timer := time.AfterFunc(recheckBudget, func() { id.timeout(ready) })
			go id.recheck(ready, id.deadline, timer)
		}
		ready := id.checking
		id.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (id *fileCopyIdentity) timeout(ready chan struct{}) {
	id.retireIf(id.watcher, clipboardwire.RevokeUnverifiable, ready)
}

// Only one worker performs native I/O. A blocked native call cannot extend
// the authorization deadline or revive an identity after retirement.
func (id *fileCopyIdentity) recheck(ready chan struct{}, deadline time.Time, timeout *time.Timer) {
	w := id.watcher
	id.log(diag.SourceRecheckBegin, 0)

	ops, ok := w.ops.(fileClipboard)
	if !ok || id.owner == 0 {
		id.retire(w, clipboardwire.RevokeReplaced)
		return
	}
	for _, delay := range []time.Duration{0, 10, 20, 40, 80, 80} {
		if delay > 0 {
			timer := time.NewTimer(min(delay*time.Millisecond, time.Until(deadline)))
			select {
			case <-timer.C:
			case <-ready:
				timer.Stop()
				return
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		if !id.EnumerationAlive() {
			id.retire(w, clipboardwire.RevokePolicy)
			return
		}
		if w.ops.sequence() == 0 {
			continue
		}
		c, seq, err := ops.readHDROP(id.owner, id.EnumerationAlive)
		if errors.Is(err, ErrPaused) {
			id.retire(w, clipboardwire.RevokePolicy)
			return
		}
		if errors.Is(err, ErrNoUpdate) || err == nil && (c.fileOwner != id.owner || c.Item.Kind != clipboardwire.KindFileList || !slices.Equal(c.LocalPaths, id.paths)) {
			id.retire(w, clipboardwire.RevokeReplaced)
			return
		}
		if err != nil || seq == 0 {
			continue
		}
		id.mu.Lock()
		verify, same := id.verifyRoots, id.sameSource
		id.mu.Unlock()
		// A listener notification can arrive while metadata is still
		// being enumerated. Confirm owner and paths now, but never grant
		// publication or reads until the bound snapshot also passes.
		if verify != nil {
			err = verify(id.EnumerationAlive)
			if errors.Is(err, clipboardwire.ErrFileBusy) {
				continue
			}
		} else if same != nil && !same(id.EnumerationAlive) {
			err = clipboardwire.ErrFileStale
		}
		if err != nil {
			id.retire(w, clipboardwire.RevokeSourceChanged)
			return
		}
		if !id.allowed() {
			id.retire(w, clipboardwire.RevokePolicy)
			return
		}
		if w.ops.sequence() != seq {
			continue
		}
		id.mu.Lock()
		if id.checking == ready && time.Now().Before(deadline) {
			timeout.Stop()
			id.seq, id.checking = seq, nil
			id.unverified = same == nil
			if !id.unverified {
				id.log(diag.SourceRecheckValid, 0)
			}
			close(ready)
		}
		id.mu.Unlock()
		return
	}
	// All native attempts returned. Finish the remaining grace period here
	// so the final observation precedes notification of the caller. If the
	// watchdog fired first, it owns retirement.
	if timeout.Stop() {
		wait := time.NewTimer(time.Until(deadline))
		defer wait.Stop()
		select {
		case <-ready:
		case <-wait.C:
			id.timeout(ready)
		}
	}
}
