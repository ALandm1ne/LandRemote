package winclipboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
)

// RenderHandler runs off the message thread. Bind the receiver to request,
// verify Begin.Total against expected, and cancel its assembler on ctx.Done.
// The response transfers ownership of the bytes and the Begin digest.
type RenderHandler func(ctx context.Context, request clipboardwire.Message, expected uint32) (Rendered, error)
type Rendered struct {
	Data   []byte
	SHA256 [32]byte
}

func (v Rendered) validate(f clipboardwire.Format, expected uint32) error {
	if len(v.Data) != int(expected) || sha256.Sum256(v.Data) != v.SHA256 {
		return ErrUnsupported
	}
	return clipboardwire.ValidateData(f, v.Data)
}

type delayedOps interface {
	listen(bool) error
	install(clipboardwire.Message, uint32, func() bool, func()) (uint32, error)
	discard() error
}

// EmptyClipboard can synchronously reenter the owner window on another
// thread. Window callbacks never acquire Watcher.mu, even during teardown.
type renderer struct {
	mu        sync.Mutex
	epoch     uint64
	offer     clipboardwire.Message
	cache     map[clipboardwire.Format]Rendered
	published map[uintptr]bool
	cancel    context.CancelFunc
	next      uint64
}

func (w *Watcher) permit(k clipboardwire.Kind) bool {
	if w.opts.AllowedKind == nil {
		return true
	}
	return w.opts.AllowedKind(k) && (k != clipboardwire.KindFileList || w.opts.AllowedKind(clipboardwire.KindText))
}
func (w *Watcher) permitFormat(f clipboardwire.Format) bool {
	return (f&clipboardwire.FormatUTF8 == 0 || w.permit(clipboardwire.KindText)) &&
		(f&clipboardwire.FormatPNG == 0 || w.permit(clipboardwire.KindImagePNG))
}

func (w *Watcher) destroyOffer() (unresolved bool) {
	r := &w.render
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	w.echo.ReleaseOffer(r.offer.Ref)
	// One native UTF-16 representation and two image representations.
	want := 0
	if r.offer.Format&clipboardwire.FormatUTF8 != 0 {
		want++
	}
	if r.offer.Format&clipboardwire.FormatPNG != 0 {
		want += 2
	}
	unresolved = len(r.published) < want
	r.epoch = 0
	r.offer = clipboardwire.Message{}
	r.cache = nil
	r.published = nil
	return
}

func (w *Watcher) activate(m clipboardwire.Message, epoch uint64) {
	w.destroyOffer()
	r := &w.render
	r.mu.Lock()
	r.epoch = epoch
	r.offer = m
	r.cache = make(map[clipboardwire.Format]Rendered, 2)
	r.published = make(map[uintptr]bool, 3)
	r.mu.Unlock()
}

func (w *Watcher) InstallRemoteOffer(m clipboardwire.Message) error {
	_, err := w.InstallRemoteOfferResult(m)
	return err
}

// RenderBinding resolves the exact activated (possibly still staged) offer
// without relying on the transport's last committed remote pointer.
func (w *Watcher) RenderBinding(id clipboardwire.Ref) (clipboardwire.Message, uint64, bool) {
	r := &w.render
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.epoch == 0 || r.offer.Ref != id || w.paused.Load() || w.closing.Load() {
		return clipboardwire.Message{}, 0, false
	}
	return r.offer, r.epoch, true
}

func (w *Watcher) InstallRemoteOfferResult(m clipboardwire.Message) (InstallResult, error) {
	unchanged := InstallResult{Outcome: InstallUnchanged}
	if m.Opcode != clipboardwire.OpOffer || m.Validate() != nil {
		return unchanged, ErrUnsupported
	}
	expected := w.ops.sequence()
	var cleanup func()
	w.publicationMu.Lock()
	w.mu.Lock()
	defer func() {
		w.mu.Unlock()
		w.publicationMu.Unlock()
		if cleanup != nil {
			cleanup()
		}
	}()
	if !w.gate() || !w.permitFormat(m.Format) {
		return unchanged, ErrPaused
	}
	ops, ok := w.ops.(delayedOps)
	if !ok || w.opts.Render == nil {
		return unchanged, ErrUnsupported
	}
	if m.Origin == w.opts.originID() || w.echo.SuppressOffer(m.Ref) {
		return InstallResult{Outcome: InstallSuppressed}, nil
	}
	if expected == 0 || w.ops.sequence() != expected {
		return unchanged, ErrNoUpdate
	}
	txn, finish := w.beginPublication(m.Ref)
	grant := w.transition.Load()
	valid := func() bool {
		return w.transition.Load() == grant && !w.paused.Load() && !w.closing.Load() && w.opts.Allowed() && w.permitFormat(m.Format)
	}
	var err error
	result := txn
	var started atomic.Bool
	job := func(abandoned func() bool) {
		started.Store(true)
		if abandoned() {
			err = ErrPaused
			return
		}
		event := diag.Event{Stage: diag.PublicationNativeStarted, Operation: m.UpdateID, GrantRev: m.Generation, PublishRev: txn.PublishEpoch}
		event.ParentSequence = diag.Record(event)
		allowed := func() bool { return !abandoned() && valid() }
		active := false
		result.Sequence, err = ops.install(m, expected, allowed, func() {
			result.Outcome = InstallPartial
			if allowed() {
				w.activate(m, txn.PublishEpoch)
				active = true
			}
		})
		if err == nil && (!active || result.Sequence == 0 || w.ops.sequence() != result.Sequence) {
			result.Outcome = InstallReplaced
			err = ErrNoUpdate
		}
		if err == nil && !allowed() {
			err = ErrPaused
		}
		if err != nil {
			var eno syscall.Errno
			if errors.As(err, &eno) {
				result.Win32 = uint32(eno)
			}
			if active {
				w.destroyOffer()
			}
		} else {
			result.Outcome = InstallPublished
			result.OwnerCurrent = true
		}
		event.Stage, event.Win32, event.Cause = diag.PublicationNativeReturned, result.Win32, uint16(result.Outcome)
		diag.Record(event)
	}
	w.mu.Unlock()
	var dispatchErr error
	if w.runSTA != nil {
		dispatchErr = w.runSTA(job)
	} else {
		job(func() bool { return false })
	}
	w.mu.Lock()
	if dispatchErr != nil {
		// The STA can still own result and err. Never inspect either on timeout.
		if !started.Load() {
			finish(false)
			return txn, dispatchErr
		}
		txn.Outcome = InstallUnknown
		w.destroyOffer()
		finish(true)
		return txn, dispatchErr
	}
	finish(result.Outcome != InstallUnchanged)
	if err != nil {
		return result, err
	}
	if !valid() {
		w.destroyOffer()
		result.Outcome = InstallPartial
		return result, ErrPaused
	}
	r := &w.render
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offer.Ref != m.Ref || r.epoch != txn.PublishEpoch {
		result.Outcome = InstallReplaced
		result.OwnerCurrent = false
		return result, ErrNoUpdate
	}
	w.echo.RecordOffer(m.Ref, result.Sequence)
	w.lastSeq = result.Sequence
	if w.opts.CommitRemoteOffer != nil {
		cleanup = w.opts.CommitRemoteOffer(m)
	}
	diag.Record(diag.Event{Stage: diag.PublicationCommitted, Operation: m.UpdateID, GrantRev: m.Generation, PublishRev: txn.PublishEpoch})
	return result, nil
}

func renderTimeout(f clipboardwire.Format) time.Duration {
	if f == clipboardwire.FormatUTF8 {
		return 3 * time.Second
	}
	return 10 * time.Second
}

// resolve may wait for the network only on an explicit paste. The separate
// result channel also bounds waits when a transport ignores cancellation.
func (w *Watcher) resolve(f clipboardwire.Format, cachedOnly bool) (clipboardwire.Ref, Rendered, error) {
	var zero clipboardwire.Ref
	if w.paused.Load() || !w.opts.Allowed() || !w.permitFormat(f) {
		return zero, Rendered{}, ErrPaused
	}
	r := &w.render
	r.mu.Lock()
	m := r.offer
	epoch := r.epoch
	if m.Format&f == 0 {
		r.mu.Unlock()
		return zero, Rendered{}, ErrNoUpdate
	}
	if v, ok := r.cache[f]; ok {
		r.mu.Unlock()
		return m.Ref, v, nil
	}
	if cachedOnly || r.cancel != nil || w.paused.Load() || w.closing.Load() || w.opts.Render == nil {
		r.mu.Unlock()
		return zero, Rendered{}, ErrNoUpdate
	}
	ctx, cancel := context.WithTimeout(context.Background(), renderTimeout(f))
	r.cancel = cancel
	r.next++
	req := clipboardwire.Message{Opcode: clipboardwire.OpRequest, Ref: m.Ref, Format: f, RequestID: r.next}
	r.mu.Unlock()
	defer cancel()
	expected := m.TextLen
	if f == clipboardwire.FormatPNG {
		expected = m.PNGLen
	}
	type result struct {
		v   Rendered
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := w.opts.Render(ctx, req, expected)
		if err == nil {
			err = v.validate(f, expected)
		}
		if err == nil {
			v.Data = bytes.Clone(v.Data)
		}
		ch <- result{v, err}
	}()
	var out result
	// A synchronously sent WM_DESTROYCLIPBOARD must still reach the
	// window procedure while a paste is outstanding.
	pump, canPump := w.ops.(interface{ pumpDestroy() })
	var tick <-chan time.Time
	if canPump {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}
wait:
	for {
		select {
		case <-ctx.Done():
			out.err = ctx.Err()
			break wait
		case out = <-ch:
			break wait
		case <-tick:
			pump.pumpDestroy()
		}
	}
	allowed := !w.paused.Load() && !w.closing.Load() && w.opts.Allowed() && w.permitFormat(f)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.epoch != epoch || r.offer.Ref != m.Ref || r.next != req.RequestID {
		return zero, Rendered{}, ErrNoUpdate
	}
	r.cancel = nil
	if ctx.Err() != nil {
		return zero, Rendered{}, ctx.Err()
	}
	if !allowed {
		return zero, Rendered{}, ErrPaused
	}
	if out.err != nil {
		return zero, Rendered{}, out.err
	}
	r.cache[f] = out.v
	return m.Ref, out.v, nil
}
